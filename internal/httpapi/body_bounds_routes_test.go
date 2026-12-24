package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// The tests in this file prove that a route reads its whole body through its
// own limit. A larger body gets 413 and writes nothing, and a body of exactly
// the limit gets the answer that it always got.

const (
	boundsOwnerToken = "bounds-owner-token"
	boundsPassword   = "correct horse battery staple"
	boundsOrigin     = "https://conveyor.example"
	bodyTooLargeText = "request body exceeds the size limit\n"
)

// boundsRequest is one valid request to a route of a fresh fixture.
type boundsRequest struct {
	server *Server
	path   string
	header map[string]string
	body   string
	// rows reads what the successful act writes, with the events around it.
	rows func() any
}

// boundsRoute is one route that reads its body through a limit, with the answer
// to its valid request.
type boundsRoute struct {
	key    string
	limit  int64
	setup  func(*testing.T) boundsRequest
	status int
	// answer lists text that the successful answer holds.
	answer []string
	// form marks a multipart body. It is padded after its closing boundary.
	form bool
	// readOnly marks a request that writes nothing even when it succeeds.
	readOnly bool
	// issuesCookie marks a route whose success signs the caller in.
	issuesCookie bool
}

// boundsFixture serves one volatile backend with an operator who owns the
// deployment, a second account, and the workspace demo.
type boundsFixture struct {
	t      *testing.T
	st     store.Backend
	ctx    context.Context
	server *Server
	owner  core.IdentityUser
}

func newBoundsFixture(t *testing.T) *boundsFixture {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	cfg := &config.Config{
		Workspace: "demo", MaxBounces: 4, Database: config.Database{Backend: "memory"},
		Repos: []config.Repo{{Name: "conveyor", URL: "https://example.com/conveyor", Base: "main"}},
		Routing: config.Routing{
			Triage: config.TriageRoute{Model: "gpt", TimeoutText: "1h"},
			Stages: map[string]config.StageRoute{"spec": {TimeoutText: "30m"}, "implement": {TimeoutText: "4h"}, "review": {TimeoutText: "1h"}},
		},
		Review:    config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
		Execution: config.ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: true},
	}
	_, err := st.BootstrapWorkspaceConfig(ctx, cfg)
	requireOKHTTP(t, err)
	_, err = st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Bounds", Email: "owner@example.test", DisplayName: "Owner"}, boundsOwnerToken)
	requireOKHTTP(t, err)
	owner, err := st.VerifyPersonalAccessToken(ctx, boundsOwnerToken)
	requireOKHTTP(t, err)
	f := &boundsFixture{t: t, st: st, ctx: ctx, owner: owner, server: NewServer(st)}
	_, err = st.GrantWorkspaceRole(f.ownerContext(), owner.Email, "demo", core.WorkspaceRoleOperator)
	requireOKHTTP(t, err)
	f.server.Workspaces, f.server.ConfigStore, f.server.Deployment = st, st, cfg
	f.server.Repos = []string{"conveyor"}
	f.server.InvitationDelivery.PublicURL = boundsOrigin
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	f.server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Bounded task", nil }
	f.server.Monitor = &monitor.Service{Store: st, WorkspaceID: "demo", Enabled: true, Repositories: map[string]struct{}{"conveyor": {}}, Intake: f.server.CreateMonitorTask}
	f.server.Planning = &planning.Service{Store: st, Agent: planningHTTPAgent{output: `{"response_text":"Name the repository.","tool_calls":[]}`}, Model: "planner", Prompt: planningHTTPPrompt}
	return f
}

func (f *boundsFixture) ownerContext() context.Context {
	return store.WithActor(store.WithCredential(f.ctx, core.AuthenticatedCredential{ID: "owner", OwnerUserID: f.owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(f.owner.ID), Role: core.ActorUser})
}

// request is a valid request of the owner's access token. read returns the
// rows that the act writes.
func (f *boundsFixture) request(path, body string, read func() (any, error)) boundsRequest {
	return boundsRequest{server: f.server, path: path, body: body, header: map[string]string{"Authorization": "Bearer " + boundsOwnerToken}, rows: f.rows(read)}
}

func (f *boundsFixture) rows(read func() (any, error)) func() any {
	return func() any {
		f.t.Helper()
		rows := []any{boundsEvents(f.t, f.ctx, f.st)}
		if read != nil {
			row, err := read()
			requireOKHTTP(f.t, err)
			rows = append(rows, row)
		}
		return rows
	}
}

// linkSession signs the owner in with a sign-in link.
func (f *boundsFixture) linkSession() (core.DashboardSession, map[string]string) {
	f.t.Helper()
	link, err := f.st.IssueSignInLink(f.ctx, f.owner.Email)
	requireOKHTTP(f.t, err)
	session, _, err := f.st.RedeemSignInLink(f.ctx, link.Value)
	requireOKHTTP(f.t, err)
	return session, boundsSessionHeader(session)
}

// passwordSession gives the owner a password and signs them in with it.
func (f *boundsFixture) passwordSession() map[string]string {
	f.t.Helper()
	f.password()
	session, _, err := f.st.SignInWithPassword(f.ctx, f.owner.Email, boundsPassword)
	requireOKHTTP(f.t, err)
	return boundsSessionHeader(session)
}

func (f *boundsFixture) password() {
	f.t.Helper()
	session, _ := f.linkSession()
	requireOKHTTP(f.t, f.st.SetOwnPassword(f.ctx, f.owner.ID, session.ID, "", boundsPassword))
}

func boundsSessionHeader(session core.DashboardSession) map[string]string {
	return map[string]string{"Cookie": dashboardSessionCookie + "=" + session.Value, "X-Conveyor-CSRF": "1", "Origin": boundsOrigin}
}

// boundsEvents reads every event of the workspace: those without a task, which
// hold the account, session and sign-in link events, those of each task, and
// the event log.
func boundsEvents(t *testing.T, ctx context.Context, st store.Store) any {
	t.Helper()
	tasks, err := st.ListTasks(ctx)
	requireOKHTTP(t, err)
	general, err := st.ListEvents(ctx, "")
	requireOKHTTP(t, err)
	events := map[string][]core.Event{"": general}
	for _, task := range tasks {
		events[task.ID], err = st.ListEvents(ctx, task.ID)
		requireOKHTTP(t, err)
	}
	var logged []eventlog.Event
	if log, ok := st.(interface{ Log() eventlog.Store }); ok {
		workspace, _ := store.WorkspaceFromContext(ctx)
		logged, err = log.Log().Tail(ctx, workspace, 0, 0)
		requireOKHTTP(t, err)
	}
	return []any{tasks, events, logged}
}

func boundsJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	requireOKHTTP(t, err)
	return string(data)
}

const (
	boundsRequirement = "# Bounds\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Bodies are bounded.\n```"
	boundsDesign      = "# Bounds\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```"
	boundsBoundary    = "bounds-boundary"
)

func (f *boundsFixture) requirement(confirm bool) {
	f.t.Helper()
	_, _, err := f.st.CreateRequirement(f.ctx, core.Requirement{ID: "req-bounds", Title: "Bounds"}, core.RequirementVersion{Content: boundsRequirement, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bodies are bounded."}}, Origin: core.RequirementOriginOperator})
	requireOKHTTP(f.t, err)
	if confirm {
		_, _, err = f.st.ConfirmRequirementVersion(f.ctx, "req-bounds", 1)
		requireOKHTTP(f.t, err)
	}
}

func (f *boundsFixture) requirementRows() (any, error) {
	documents, err := f.st.ListRequirements(f.ctx, true)
	if err != nil {
		return nil, err
	}
	rows := []any{documents}
	for _, document := range documents {
		versions, err := f.st.ListRequirementVersions(f.ctx, document.ID)
		if err != nil {
			return nil, err
		}
		rows = append(rows, versions)
	}
	return rows, nil
}

func (f *boundsFixture) design(confirm bool) {
	f.t.Helper()
	_, _, err := f.st.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "design-bounds", Title: "Bounds", Category: "Architecture"}, core.SystemDesignVersion{Content: boundsDesign, Origin: core.SystemDesignOriginOperator})
	requireOKHTTP(f.t, err)
	if confirm {
		_, _, err = f.st.ConfirmSystemDesignVersion(f.ctx, "design-bounds", 1)
		requireOKHTTP(f.t, err)
	}
}

func (f *boundsFixture) designRows() (any, error) {
	documents, err := f.st.ListSystemDesigns(f.ctx, true)
	if err != nil {
		return nil, err
	}
	rows := []any{documents}
	for _, document := range documents {
		versions, err := f.st.ListSystemDesignVersions(f.ctx, document.ID)
		if err != nil {
			return nil, err
		}
		rows = append(rows, versions)
	}
	return rows, nil
}

func (f *boundsFixture) planningSession() {
	f.t.Helper()
	_, err := f.st.CreatePlanningSession(f.ctx, core.PlanningSession{ID: "session-bounds"})
	requireOKHTTP(f.t, err)
}

func (f *boundsFixture) planningRows() (any, error) {
	sessions, err := f.st.ListPlanningSessions(f.ctx)
	if err != nil {
		return nil, err
	}
	rows := []any{sessions}
	for _, session := range sessions {
		messages, err := f.st.ListPlanningMessages(f.ctx, session.ID)
		if err != nil {
			return nil, err
		}
		events, err := f.st.(interface {
			ListPlanningSessionEvents(context.Context, string) ([]core.Event, error)
		}).ListPlanningSessionEvents(f.ctx, session.ID)
		if err != nil {
			return nil, err
		}
		rows = append(rows, messages, events)
	}
	return rows, nil
}

func (f *boundsFixture) memberRows() (any, error) {
	members, err := f.st.ListWorkspaceMembers(f.ownerContext(), f.owner.ID, "demo")
	if err != nil {
		return nil, err
	}
	invitations, err := f.st.ListWorkspaceInvitations(f.ownerContext(), "demo")
	return []any{members, invitations}, err
}

// configRows holds the workspace records and the stored configuration, whose
// version number rises with every write.
func (f *boundsFixture) configRows() (any, error) {
	workspaces, err := f.st.ListWorkspaces(f.ctx)
	if err != nil {
		return nil, err
	}
	record, err := f.st.WorkspaceConfig(f.ctx)
	return []any{workspaces, record}, err
}

func (f *boundsFixture) monitorRows() (any, error) {
	status, err := f.st.MonitorStatus(f.ctx, true, time.Time{})
	return []any{status.Drift, status.DriftCount}, err
}

func (f *boundsFixture) referenceRows() (any, error) {
	documents, err := f.st.ListReferenceDocuments(f.ctx, true)
	if err != nil {
		return nil, err
	}
	rows := []any{documents}
	for _, document := range documents {
		versions, err := f.st.ListReferenceDocumentVersions(f.ctx, document.ID)
		if err != nil {
			return nil, err
		}
		rows = append(rows, versions)
	}
	return rows, nil
}

func (f *boundsFixture) artifactRows() (any, error) { return f.st.ListArtifacts(f.ctx) }

// boundsForm is a complete multipart body that ends at its closing boundary.
func boundsForm(fields map[string]string, filename, contentType, content string) string {
	var body strings.Builder
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		fmt.Fprintf(&body, "--%s\r\nContent-Disposition: form-data; name=%q\r\n\r\n%s\r\n", boundsBoundary, name, fields[name])
	}
	fmt.Fprintf(&body, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=%q\r\nContent-Type: %s\r\n\r\n%s\r\n--%s--\r\n", boundsBoundary, filename, contentType, content, boundsBoundary)
	return body.String()
}

func (f *boundsFixture) formRequest(path, body string, read func() (any, error)) boundsRequest {
	request := f.request(path, body, read)
	request.header["Content-Type"] = "multipart/form-data; boundary=" + boundsBoundary
	return request
}

func boundsReferenceCreate(t *testing.T) boundsRequest {
	f := newBoundsFixture(t)
	return f.formRequest("/v1/reference-documents?workspace_id=demo", boundsForm(map[string]string{"name": "Guide"}, "guide.md", "text/markdown", "# Guide"), f.referenceRows)
}

func boundsReferenceSupersede(t *testing.T) boundsRequest {
	f := newBoundsFixture(t)
	_, _, err := f.st.CreateReferenceDocument(f.ctx, core.ReferenceDocument{ID: "ref-bounds", Name: "Guide"}, core.ReferenceDocumentVersion{Filename: "guide.md", ContentType: "text/markdown", Content: "# One"})
	requireOKHTTP(t, err)
	return f.formRequest("/v1/reference-documents/ref-bounds/versions?workspace_id=demo", boundsForm(nil, "guide.md", "text/markdown", "# Two"), f.referenceRows)
}

func boundsArtifactUpload(t *testing.T) boundsRequest {
	f := newBoundsFixture(t)
	return f.formRequest("/v1/artifacts?workspace_id=demo", boundsForm(nil, "note.txt", "text/plain", "A note."), f.artifactRows)
}

func boundsWorkspaceCreate(t *testing.T) boundsRequest {
	f := newBoundsFixture(t)
	return f.request("/v1/workspaces", `{"id":"fresh","name":"Fresh"}`, f.configRows)
}

func boundsConfigPut(path string) func(*testing.T) boundsRequest {
	return func(t *testing.T) boundsRequest {
		f := newBoundsFixture(t)
		record, err := f.st.WorkspaceConfig(f.ctx)
		requireOKHTTP(t, err)
		document := contextualWorkspaceDocument()
		document.StageTimeouts["implement"] = "45m"
		request := f.request(path, boundsJSON(t, map[string]any{"document": document}), f.configRows)
		request.header["If-Match"] = fmt.Sprint(record.Version)
		return request
	}
}

func boundsPlanningMessage(path string) func(*testing.T) boundsRequest {
	return func(t *testing.T) boundsRequest {
		f := newBoundsFixture(t)
		f.planningSession()
		return f.request("/v1/planning-sessions/session-bounds/"+path+"?workspace_id=demo", `{"message":{"role":"user","parts":[{"type":"text","text":"Plan it."}]}}`, f.planningRows)
	}
}

func boundsPasswordSignIn(t *testing.T) boundsRequest {
	f := newBoundsFixture(t)
	f.password()
	now := time.Now()
	f.server.passwordAttempts().now = func() time.Time { return now }
	request := f.request("/v1/sign-in/password", `{"email":"owner@example.test","password":"`+boundsPassword+`"}`, func() (any, error) {
		return fmt.Sprintf("%+v", f.server.passwordAttempts().windows), nil
	})
	request.header = map[string]string{"X-Conveyor-CSRF": "1", "Origin": boundsOrigin}
	return request
}

func boundsSummary(t *testing.T) boundsRequest {
	f := newSummarySurfaceFixture(t)
	token := f.user("usr_executor", core.WorkspaceRoleExecutor)
	f.user("usr_viewer", core.WorkspaceRoleViewer)
	taskID, _ := f.settledSummaryTask("bounds")
	return boundsRequest{
		server: f.server, header: map[string]string{"Authorization": "Bearer " + token},
		path: "/v1/tasks/" + taskID + "/review-rounds/1/summaries?workspace_id=" + governanceWorkspace,
		body: `{"request_id":"bounds","summary":"Seat 1 found one defect.","author_model":"model","findings":[{"severity":"blocking","problem":"Defect.","seats":[1]}]}`,
		rows: func() any { return boundsEvents(t, f.ctx, f.store) },
	}
}

func boundsObservation(t *testing.T) boundsRequest {
	s, worker, id := verificationHTTPFixture(t)
	st := s.Store.(store.Backend)
	call := func(name string, args map[string]any) any {
		t.Helper()
		args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
		value, err := s.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(worker), name, args)
		requireOKHTTP(t, err)
		return value
	}
	prepared := call("prepare_verification", map[string]any{"request_key": "prepare"}).(store.VerificationSnapshot).Contexts[0]
	contextID := prepared.ID
	obligation := call("register_verification_obligation", map[string]any{
		"context_id": contextID, "obligation_id": "observe", "description": "Observe fixture", "observation_procedure": "Read fixture state",
		"sources": []any{map[string]any{"document_id": "req-fixture", "version": 1, "section_id": "REQ-1"}},
		"contract": map[string]any{
			"id": "observe", "kind": "observation", "argv": []string{}, "cwd": ".", "timeout_seconds": 30, "stages": []string{"verify"}, "prerequisites": []any{}, "permissions": []any{}, "inputs": []any{},
			"required_assertions": []string{}, "retry_policy": "safe_to_replay", "safety_basis": "read only", "operations": []any{},
			"evidence_outputs": []any{map[string]any{"type": "operator_observation", "schema_version": 1, "minimum_items": 1}}, "supports": []any{},
		},
	}).(store.VerificationReceipt)
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}
	environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}
	run := call("start_verification_attempt", map[string]any{
		"context_id": contextID, "start_key": "start", "subject": subject, "effective_actions": []core.VerificationPermission{}, "effective_permissions": []any{}, "safe_inputs": map[string]any{},
		"environment": environment,
		"coverage": store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{
			Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Current observation", Subjects: []core.VerificationSubject{subject},
		}}},
	}).(store.VerificationReceipt)
	order, err := st.GetWorkOrder(worker, id)
	requireOKHTTP(t, err)
	at := time.Now().UTC().Format(time.RFC3339Nano)
	call("submit_verification_evidence", map[string]any{"context_id": contextID, "run_id": run.ID, "submission_key": "support", "evidence": []core.VerificationEvidence{{
		SchemaVersion: 1, ID: "support", SubmissionKey: "support", Type: "state_observation", CapturedAt: at, CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"},
		WorkspaceID: "demo", TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ContextID: contextID, RunID: run.ID, Subject: subject,
		Revisions: prepared.Revisions, GoverningPins: prepared.GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: environment, Artifacts: []core.VerificationArtifactReference{},
		Payload: core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: at, Value: core.JSONPayload("observed")}),
	}}})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	_, err = st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Bounds", Email: "owner@example.test", DisplayName: "Owner"}, boundsOwnerToken)
	requireOKHTTP(t, err)
	owner, err := st.VerifyPersonalAccessToken(ctx, boundsOwnerToken)
	requireOKHTTP(t, err)
	s.Workspaces = st
	f := &boundsFixture{t: t, st: st, ctx: ctx, owner: owner, server: s}
	_, err = st.GrantWorkspaceRole(f.ownerContext(), owner.Email, "demo", core.WorkspaceRoleOperator)
	requireOKHTTP(t, err)
	body := boundsJSON(t, map[string]any{"context_id": contextID, "run_id": run.ID, "idempotency_key": "observation", "fact": "The fixture is ready.", "supporting": []any{map[string]any{"evidence_id": "support"}}})
	return f.request("/v1/tasks/verification-http/verification/observations?workspace_id=demo", body, func() (any, error) {
		return s.Store.(store.VerificationReader).ReadVerificationPage(f.ownerContext(), store.VerificationAccess{TaskID: "verification-http", UserID: owner.ID}, store.VerificationPageRequest{Kind: "evidence", ContextID: contextID, Limit: 50})
	})
}

func boundsVerificationPrepare(t *testing.T) boundsRequest {
	s, ctx, id := verificationHTTPFixture(t)
	s.Credentials = staticCredentialVerifier{boundsOwnerToken: {ID: "pat-fixture", OwnerUserID: "fixture", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	return boundsRequest{
		server: s, path: "/v1/work-orders/" + id + "/verification/prepare-verification",
		header: map[string]string{"Authorization": "Bearer " + boundsOwnerToken, "X-Workspace-ID": "demo"},
		body:   `{"workspace_id":"demo","session_id":"session","client_token":"token","request_key":"bounds"}`,
		rows:   func() any { return boundsEvents(t, ctx, s.Store) },
	}
}

func boundsContextRefresh(t *testing.T) boundsRequest {
	f := newWo49946cClaim(t, "refresh_work_order_context")
	body := f.with(nil)
	delete(body, "work_order_id")
	return boundsRequest{
		server: f.server, path: "/v1/work-orders/" + f.order + "/context-refresh", body: f41292JSON(t, body),
		header: map[string]string{"Authorization": "Bearer pat-" + f.person.OwnerUserID},
		rows:   func() any { return boundsEvents(t, f.ctx, f.st) },
	}
}

func boundsReviewSeats(t *testing.T) boundsRequest {
	_, st := seatHTTPFixture(t, nil)
	members := &membershipFixture{workspaces: []core.Workspace{{ID: "alpha"}}, roles: map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}, "contributor": {"alpha": core.WorkspaceRoleContributor}}}
	server := NewServer(st)
	server.Workspaces, server.Memberships = members, members
	server.WorkOrders = &workorder.Service{Store: st}
	server.Credentials = staticCredentialVerifier{
		boundsOwnerToken:    {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"contributor-token": {ID: "pat_contributor", OwnerUserID: "contributor", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	return boundsRequest{
		server: server, path: "/v1/tasks/seat-http/review-round/seats?workspace_id=alpha", body: `{"request_id":"bounds","reason":"second opinion","add":1}`,
		header: map[string]string{"Authorization": "Bearer " + boundsOwnerToken},
		rows: func() any {
			ctx := store.WithWorkspace(t.Context(), "alpha")
			orders, err := st.ListTaskWorkOrders(ctx, "seat-http")
			requireOKHTTP(t, err)
			return []any{orders, boundsEvents(t, ctx, st)}
		},
	}
}

// boundsRoutes lists every route that this file covers.
func boundsRoutes() []boundsRoute {
	const demo = "?workspace_id=demo"
	owner := func(path, body string, seed func(*boundsFixture), rows func(*boundsFixture) func() (any, error)) func(*testing.T) boundsRequest {
		return func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			if seed != nil {
				seed(f)
			}
			return f.request(path, body, rows(f))
		}
	}
	requirements := func(f *boundsFixture) func() (any, error) { return f.requirementRows }
	designs := func(f *boundsFixture) func() (any, error) { return f.designRows }
	members := func(f *boundsFixture) func() (any, error) { return f.memberRows }
	sessions := func(f *boundsFixture) func() (any, error) { return f.planningRows }
	monitored := func(f *boundsFixture) func() (any, error) { return f.monitorRows }
	onlyEvents := func(*boundsFixture) func() (any, error) { return nil }
	mcpTask := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"create_task","arguments":{"workspace_id":"demo","body":"Bound the body.","repo":"conveyor","idempotency_key":"bounds"}}}`

	return []boundsRoute{
		{key: "POST /v1/sign-in/redeem", limit: 4096, status: 200, answer: []string{`"onboarding_required":true`, `"email":"owner@example.test"`}, issuesCookie: true, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			link, err := f.st.IssueSignInLink(f.ctx, f.owner.Email)
			requireOKHTTP(t, err)
			request := f.request("/v1/sign-in/redeem", boundsJSON(t, map[string]string{"token": link.Value}), nil)
			request.header = map[string]string{}
			return request
		}},
		{key: "POST /v1/users", limit: 4096, status: 200, answer: []string{`{"accepted":true}`}, setup: owner("/v1/users", `{"email":"new@example.test","display_name":"New"}`, func(f *boundsFixture) {
			_, err := f.st.GrantWorkspaceRole(f.ownerContext(), "new@example.test", "demo", core.WorkspaceRoleViewer)
			requireOKHTTP(f.t, err)
		}, members)},
		{key: "POST /v1/workspaces/{workspace_id}/members", limit: 4096, status: 201, answer: []string{`"email":"member@example.test"`, `"role":"viewer"`}, setup: owner("/v1/workspaces/demo/members", `{"email":"member@example.test","role":"viewer"}`, func(f *boundsFixture) {
			_, err := f.st.ProvisionIdentityUser(f.ctx, "member@example.test", "Member")
			requireOKHTTP(f.t, err)
		}, members)},
		{key: "POST /v1/tokens", limit: 4096, status: 201, answer: []string{`"label":"laptop"`, `"value":"cv_pat_`}, setup: owner("/v1/tokens", `{"label":"laptop"}`, nil, func(f *boundsFixture) func() (any, error) {
			return func() (any, error) {
				tokens, err := f.st.ListOwnPersonalAccessTokens(f.ctx, f.owner.ID)
				var rows []string
				for _, token := range tokens {
					rows = append(rows, token.ID+" "+token.Label)
				}
				return rows, err
			}
		})},
		{key: "POST /v1/requirements/{id}/versions/{version}/confirm", limit: 1 << 20, status: 200, answer: []string{`"requirement":`, `"current_version":1`}, setup: owner("/v1/requirements/req-bounds/versions/1/confirm"+demo, `{"note":"Agreed."}`, func(f *boundsFixture) { f.requirement(false) }, requirements)},
		{key: "POST /v1/requirements/{id}/versions/{version}/dismiss", limit: 1 << 20, status: 200, answer: []string{`"requirement":`, `"version":`}, setup: owner("/v1/requirements/req-bounds/versions/1/dismiss"+demo, `{"note":"Not now."}`, func(f *boundsFixture) { f.requirement(false) }, requirements)},
		{key: "POST /v1/system-designs/{id}/versions/{version}/confirm", limit: 1 << 20, status: 200, answer: []string{`"document":`, `"current_version":1`}, setup: owner("/v1/system-designs/design-bounds/versions/1/confirm"+demo, `{"note":"Agreed."}`, func(f *boundsFixture) { f.design(false) }, designs)},
		{key: "POST /v1/system-designs/{id}/versions/{version}/dismiss", limit: 1 << 20, status: 200, answer: []string{`"document":`, `"version":`}, setup: owner("/v1/system-designs/design-bounds/versions/1/dismiss"+demo, `{"note":"Not now."}`, func(f *boundsFixture) { f.design(false) }, designs)},
		{key: "POST /v1/monitor/observations", limit: 1 << 20, status: 202, answer: []string{`"occurrence_id":"commit:abc"`}, setup: owner("/v1/monitor/observations"+demo, `{"repository":"conveyor","kind":"direct_push","occurrence_id":"commit:abc","source_url":"https://github.com/acme/conveyor/commit/abc","commit_sha":"abc"}`, nil, monitored)},
		{key: "POST /v1/monitor/drift/{id}/resolve", limit: 1 << 20, status: 200, answer: []string{`"id":"drift-bounds"`, `"outcome":"conflict_resolved"`}, setup: owner("/v1/monitor/drift/drift-bounds/resolve"+demo, `{"outcome":"conflict_resolved"}`, func(f *boundsFixture) {
			requireOKHTTP(f.t, f.st.CreateTask(f.ctx, core.Task{ID: "drift-task", Workspace: "demo", Repo: "conveyor", Title: "Reconcile", State: core.TaskQueued, CreatedAt: time.Now().UTC()}))
			_, _, err := f.st.RecordDrift(f.ctx, monitor.Drift{ID: "drift-bounds", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://github.com/acme/conveyor/commit/abc", CommitSHA: "abc", TaskID: "drift-task", DetectedAt: time.Now().UTC()})
			requireOKHTTP(f.t, err)
		}, monitored)},
		{key: "POST /v1/planning-sessions/{id}/abandon", limit: 1 << 20, status: 200, answer: []string{`"id":"session-bounds"`, `"abandoned"`}, setup: owner("/v1/planning-sessions/session-bounds/abandon"+demo, `{"reason":"No longer needed."}`, (*boundsFixture).planningSession, sessions)},
		{key: "POST /v1/requirements/{id}/archive", limit: 1 << 20, status: 200, answer: []string{`"id":"req-bounds"`}, setup: owner("/v1/requirements/req-bounds/archive"+demo, `{"superseded_by":[]}`, func(f *boundsFixture) { f.requirement(true) }, requirements)},
		{key: "POST /v1/system-designs/{id}/archive", limit: 1 << 20, status: 200, answer: []string{`"id":"design-bounds"`}, setup: owner("/v1/system-designs/design-bounds/archive"+demo, `{"superseded_by":[]}`, func(f *boundsFixture) { f.design(true) }, designs)},
		{key: "POST /v1/requirements", limit: 8 << 20, status: 201, answer: []string{`"requirement":`, `"id":"req-fresh"`}, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			return f.request("/v1/requirements"+demo, boundsJSON(t, map[string]string{"id": "req-fresh", "title": "Fresh", "content": boundsRequirement}), f.requirementRows)
		}},
		{key: "POST /v1/requirements/{id}/versions", limit: 8 << 20, status: 201, answer: []string{`"requirement_id":"req-bounds"`, `"version":2`}, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			f.requirement(true)
			return f.request("/v1/requirements/req-bounds/versions"+demo, boundsJSON(t, map[string]string{"content": boundsRequirement + "\n\nMore."}), f.requirementRows)
		}},
		{key: "POST /v1/system-designs", limit: 8 << 20, status: 201, answer: []string{`"document":`, `"id":"design-fresh"`}, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			return f.request("/v1/system-designs"+demo, boundsJSON(t, map[string]string{"id": "design-fresh", "title": "Fresh", "category": "Architecture", "content": boundsDesign}), f.designRows)
		}},
		{key: "POST /v1/system-designs/{id}/versions", limit: 8 << 20, status: 201, answer: []string{`"document_id":"design-bounds"`, `"version":2`}, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			f.design(true)
			return f.request("/v1/system-designs/design-bounds/versions"+demo, boundsJSON(t, map[string]string{"content": boundsDesign + "\n\nMore."}), f.designRows)
		}},
		{key: "POST /v1/decisions", limit: 8 << 20, status: 201, answer: []string{`"statement":"Bound bodies."`, `"status":"proposed"`}, setup: owner("/v1/decisions"+demo, `{"statement":"Bound bodies.","context":"Bodies were unbounded.","alternatives_rejected":"A router-wide limit."}`, nil, func(f *boundsFixture) func() (any, error) {
			return func() (any, error) { return f.st.ListDecisions(f.ctx) }
		})},
		{key: "POST /v1/workspaces", limit: 2 << 20, status: 201, answer: []string{`"id":"fresh"`, `"config_version":1`}, setup: boundsWorkspaceCreate},
		{key: "PUT /v1/workspaces/{workspace_id}/config", limit: 2 << 20, status: 200, answer: []string{`"version":2`, `"implement":"45m"`}, setup: boundsConfigPut("/v1/workspaces/demo/config")},
		{key: "PUT /v1/workspace/config", limit: 2 << 20, status: 200, answer: []string{`"version":2`, `"implement":"45m"`}, setup: boundsConfigPut("/v1/workspace/config" + demo)},
		{key: "POST /v1/sign-in/password", limit: 4096, status: 200, answer: []string{`"email":"owner@example.test"`, `"expires_at":`}, issuesCookie: true, setup: boundsPasswordSignIn},
		{key: "PUT /v1/me", limit: 4096, status: 200, answer: []string{`"display_name":"Renamed"`}, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			request := f.request("/v1/me", `{"display_name":"Renamed"}`, func() (any, error) { return f.st.VerifyPersonalAccessToken(f.ctx, boundsOwnerToken) })
			_, request.header = f.linkSession()
			return request
		}},
		{key: "POST /v1/password", limit: 2048, status: 204, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			request := f.request("/v1/password", `{"current_password":"`+boundsPassword+`","new_password":"another correct horse battery"}`, nil)
			request.header = f.passwordSession()
			return request
		}},
		{key: "POST /v1/work-orders/{id}/context-refresh", limit: 8192, status: 200, answer: []string{`"observation_id":`, `"observation_recorded":true`}, setup: boundsContextRefresh},
		{key: "POST /v1/planning-sessions", limit: 1 << 20, status: 201, answer: []string{`"goal":"requirement"`}, setup: owner("/v1/planning-sessions"+demo, `{"goal":"requirement"}`, nil, sessions)},
		{key: "POST /v1/planning-sessions/{id}/messages", limit: 1 << 20, status: 200, answer: []string{"Name the repository.", "data: [DONE]"}, setup: boundsPlanningMessage("messages")},
		{key: "POST /v1/planning-sessions/{id}/chat", limit: 1 << 20, status: 200, answer: []string{"Name the repository.", "data: [DONE]"}, setup: boundsPlanningMessage("chat")},
		{key: "POST /mcp", limit: 8 << 20, status: 200, answer: []string{`{"jsonrpc":"2.0","id":1,"result":{}}`}, readOnly: true, setup: owner("/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil, onlyEvents)},
		{key: "POST /mcp tools/call", limit: 8 << 20, status: 200, answer: []string{`"id":2`, `Bound the body.`}, setup: owner("/mcp", mcpTask, nil, onlyEvents)},
		{key: "POST /v1/work-orders/{id}/verification/{operation}", limit: 8 << 20, status: 200, answer: []string{`"Contexts":[{`, `"TaskID":"verification-http"`}, setup: boundsVerificationPrepare},
		{key: "POST /v1/tasks/{id}/verification/observations", limit: 64 << 10, status: 200, answer: []string{`"EvidenceIDs":["`}, setup: boundsObservation},
		{key: "POST /v1/artifacts/{id}/metadata-repair", limit: 1 << 20, status: 200, answer: []string{`"image/jpeg"`}, setup: func(t *testing.T) boundsRequest {
			f := newBoundsFixture(t)
			artifact, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: "legacy", ContentType: "application/binary"}, testimage.JPEG("bounds"))
			requireOKHTTP(t, err)
			return f.request("/v1/artifacts/"+artifact.ID+"/metadata-repair"+demo, `{"expected_old_content_type":"application/binary","new_content_type":"image/jpeg","request_id":"bounds"}`, f.artifactRows)
		}},
		{key: "POST /v1/tasks/{id}/review-round/seats", limit: 1 << 20, status: 200, answer: []string{`"task_id":"seat-http"`}, setup: boundsReviewSeats},
		{key: "POST /v1/tasks/{id}/review-rounds/{round}/summaries", limit: 1 << 20, status: 201, answer: []string{`"review_round":1`, `"version":1`}, setup: boundsSummary},
		{key: "POST /v1/reference-documents", limit: 2112 << 10, status: 201, answer: []string{`"name":"Guide"`, `"version":1`}, form: true, setup: boundsReferenceCreate},
		{key: "POST /v1/reference-documents/{id}/versions", limit: 2112 << 10, status: 201, answer: []string{`"version":2`}, form: true, setup: boundsReferenceSupersede},
		{key: "POST /v1/artifacts", limit: 26 << 20, status: 201, answer: []string{`"name":"note.txt"`, `"role":"task_context"`}, form: true, setup: boundsArtifactUpload},
	}
}

// boundsPadding fills a body to its limit. Every case shares it, so a case
// with the largest limit allocates nothing of that size.
var boundsPadding = bytes.Repeat([]byte(" "), 26<<20+1)

func boundsPad(size int64) io.Reader { return bytes.NewReader(boundsPadding[:size]) }

// boundsCount counts the bytes that a handler reads from a request body.
type boundsCount struct {
	io.Reader
	read atomic.Int64
}

func (c *boundsCount) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *boundsCount) Close() error { return nil }

// boundsArrival is a request as the server received it.
type boundsArrival struct {
	length   int64
	chunked  bool
	declared string
	read     int64
}

type boundsAnswer struct {
	status  int
	header  http.Header
	body    string
	arrival boundsArrival
}

func (r boundsRequest) build(t *testing.T, method, url string, body io.Reader, length int64) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, url+r.path, io.NopCloser(body))
	requireOKHTTP(t, err)
	request.ContentLength = length
	for name, value := range r.header {
		request.Header.Set(name, value)
	}
	return request
}

// send makes one HTTP/1.1 request to the real handler. A length of -1 sends
// the body chunked. A declared length is announced first and the body follows
// only when the handler asks for it, so an answer never races the upload.
func (r boundsRequest) send(t *testing.T, method string, body io.Reader, length int64) boundsAnswer {
	t.Helper()
	var arrival boundsArrival
	finished := make(chan struct{})
	handler := r.server.Handler()
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		defer close(finished)
		arrival = boundsArrival{length: request.ContentLength, chunked: slices.Equal(request.TransferEncoding, []string{"chunked"}), declared: request.Header.Get("Content-Length")}
		counted := &boundsCount{Reader: request.Body}
		// The server decides from its own request whether an unread body still
		// arrives, so only a copy carries the counter.
		observed := request.WithContext(request.Context())
		observed.Body = counted
		handler.ServeHTTP(w, observed)
		arrival.read = counted.read.Load()
	}))
	defer listener.Close()
	request := r.build(t, method, listener.URL, body, length)
	if length >= 0 {
		request.Header.Set("Expect", "100-continue")
	}
	transport := &http.Transport{ExpectContinueTimeout: time.Minute}
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(request)
	requireOKHTTP(t, err)
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	requireOKHTTP(t, err)
	<-finished
	return boundsAnswer{status: response.StatusCode, header: response.Header, body: string(data), arrival: arrival}
}

// serve calls the handler in the process, so a test can use a body that fails
// or that no client would finish. It returns the bytes that the handler read.
func (r boundsRequest) serve(t *testing.T, method string, body io.Reader, length int64) (*httptest.ResponseRecorder, int64) {
	t.Helper()
	request := httptest.NewRequest(method, r.path, nil)
	counted := &boundsCount{Reader: body}
	request.Body, request.ContentLength = counted, length
	for name, value := range r.header {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	r.server.Handler().ServeHTTP(response, request)
	return response, counted.read.Load()
}

func boundsRequireTooLarge(t *testing.T, label string, status int, header http.Header, body string) {
	t.Helper()
	if status != http.StatusRequestEntityTooLarge || body != bodyTooLargeText || !strings.HasPrefix(header.Get("Content-Type"), "text/plain") {
		t.Fatalf("%s: status=%d type=%q body=%.300q, want a plain 413", label, status, header.Get("Content-Type"), body)
	}
	if cookies := header.Values("Set-Cookie"); len(cookies) != 0 {
		t.Fatalf("%s: a refused request set %d cookies", label, len(cookies))
	}
}

func (route boundsRoute) method() string {
	method, _, _ := strings.Cut(route.key, " ")
	return method
}

func (route boundsRoute) requireSuccess(t *testing.T, label string, answer boundsAnswer) {
	t.Helper()
	if answer.status != route.status {
		t.Fatalf("%s: status=%d body=%.300q, want %d", label, answer.status, answer.body, route.status)
	}
	for _, text := range route.answer {
		if !strings.Contains(answer.body, text) {
			t.Fatalf("%s: body=%.300q, want %q in it", label, answer.body, text)
		}
	}
	if route.status == http.StatusNoContent && answer.body != "" {
		t.Fatalf("%s: body=%.300q, want none", label, answer.body)
	}
	if signedIn := strings.HasPrefix(answer.header.Get("Set-Cookie"), dashboardSessionCookie+"="); signedIn != route.issuesCookie {
		t.Fatalf("%s: sign-in cookie present=%v, want %v", label, signedIn, route.issuesCookie)
	}
}

// boundsChangedRoutes names the covered routes a second time, apart from the
// table, so a row that disappears from the table fails the test.
const boundsChangedRoutes = `
POST /mcp
POST /mcp tools/call
POST /v1/artifacts
POST /v1/artifacts/{id}/metadata-repair
POST /v1/decisions
POST /v1/monitor/drift/{id}/resolve
POST /v1/monitor/observations
POST /v1/password
POST /v1/planning-sessions
POST /v1/planning-sessions/{id}/abandon
POST /v1/planning-sessions/{id}/chat
POST /v1/planning-sessions/{id}/messages
POST /v1/reference-documents
POST /v1/reference-documents/{id}/versions
POST /v1/requirements
POST /v1/requirements/{id}/archive
POST /v1/requirements/{id}/versions
POST /v1/requirements/{id}/versions/{version}/confirm
POST /v1/requirements/{id}/versions/{version}/dismiss
POST /v1/sign-in/password
POST /v1/sign-in/redeem
POST /v1/system-designs
POST /v1/system-designs/{id}/archive
POST /v1/system-designs/{id}/versions
POST /v1/system-designs/{id}/versions/{version}/confirm
POST /v1/system-designs/{id}/versions/{version}/dismiss
POST /v1/tasks/{id}/review-round/seats
POST /v1/tasks/{id}/review-rounds/{round}/summaries
POST /v1/tasks/{id}/verification/observations
POST /v1/tokens
POST /v1/users
POST /v1/work-orders/{id}/context-refresh
POST /v1/work-orders/{id}/verification/{operation}
POST /v1/workspaces
POST /v1/workspaces/{workspace_id}/members
PUT /v1/me
PUT /v1/workspace/config
PUT /v1/workspaces/{workspace_id}/config
`

// TestBodyBoundsRoutes sends each route a body one byte over its limit in
// three shapes: with a declared length, chunked, and chunked with the extra
// bytes after a complete value. Each is refused with 413 before the handler
// writes. The same shape with exactly the limit then succeeds in the same
// fixture, which proves that the comparison sees the write.
func TestBodyBoundsRoutes(t *testing.T) {
	var keys []string
	for _, route := range boundsRoutes() {
		keys = append(keys, route.key)
	}
	slices.Sort(keys)
	if want := strings.Fields(strings.ReplaceAll(boundsChangedRoutes, " ", "~")); !slices.Equal(strings.Fields(strings.ReplaceAll(strings.Join(keys, "\n"), " ", "~")), want) {
		t.Fatalf("covered routes:\n%s\nwant:%s", strings.Join(keys, "\n"), boundsChangedRoutes)
	}
	for _, route := range boundsRoutes() {
		t.Run(route.key, func(t *testing.T) {
			for _, shape := range []struct {
				name     string
				declared bool
				tail     bool
			}{{"declared", true, false}, {"chunked", false, false}, {"trailing", false, true}} {
				request := route.setup(t)
				// A form starts with its boundary, so its padding always follows it.
				tail := shape.tail || route.form
				body := func(size int64) (io.Reader, int64) {
					padding := boundsPad(size - int64(len(request.body)))
					length := int64(-1)
					if shape.declared {
						length = size
					}
					if tail {
						return io.MultiReader(strings.NewReader(request.body), padding), length
					}
					return io.MultiReader(padding, strings.NewReader(request.body)), length
				}
				before := boundsJSON(t, request.rows())
				over, length := body(route.limit + 1)
				answer := request.send(t, route.method(), over, length)
				boundsRequireTooLarge(t, shape.name, answer.status, answer.header, answer.body)
				if shape.declared {
					if answer.arrival != (boundsArrival{length: route.limit + 1, declared: fmt.Sprint(route.limit + 1)}) {
						t.Fatalf("%s: arrival=%+v, want the declared length and no read", shape.name, answer.arrival)
					}
				} else if answer.arrival != (boundsArrival{length: -1, chunked: true, read: route.limit + 1}) {
					t.Fatalf("%s: arrival=%+v, want a chunked body of %d bytes", shape.name, answer.arrival, route.limit+1)
				}
				if boundsJSON(t, request.rows()) != before {
					t.Fatalf("%s: the refused request changed stored rows or events", shape.name)
				}

				exact, length := body(route.limit)
				answer = request.send(t, route.method(), exact, length)
				route.requireSuccess(t, shape.name+" at the limit", answer)
				if answer.arrival.read != route.limit || answer.arrival.chunked == shape.declared {
					t.Fatalf("%s at the limit: arrival=%+v, want %d bytes read", shape.name, answer.arrival, route.limit)
				}
				if changed := boundsJSON(t, request.rows()) != before; changed == route.readOnly {
					t.Fatalf("%s at the limit: rows changed=%v, want %v", shape.name, changed, !route.readOnly)
				}
			}

			// A body that goes on costs the server one byte past the limit.
			request := route.setup(t)
			response, read := request.serve(t, route.method(), io.MultiReader(strings.NewReader(request.body), boundsPad(route.limit), boundsPad(1<<20)), -1)
			boundsRequireTooLarge(t, "longer body", response.Code, response.Header(), response.Body.String())
			if read != route.limit+1 {
				t.Fatalf("longer body: the handler read %d bytes, want %d", read, route.limit+1)
			}
		})
	}
}

// TestBodyBoundsPasswordAttempts proves that an oversized sign-in spends no
// attempt of the account or of the source address.
func TestBodyBoundsPasswordAttempts(t *testing.T) {
	request := boundsPasswordSignIn(t)
	attempt := func(password string, padding int64) *httptest.ResponseRecorder {
		body := `{"email":"owner@example.test","password":"` + password + `"}`
		response, _ := request.serve(t, http.MethodPost, io.MultiReader(strings.NewReader(body), boundsPad(padding)), -1)
		return response
	}
	counts := func() map[string]int {
		counted := map[string]int{}
		for key, window := range request.server.passwordAttempts().windows {
			counted[key] = window.count
		}
		return counted
	}
	account, source := passwordAccountLimitKey("owner@example.test"), "source:192.0.2.1"
	for spent := 1; spent < passwordAttemptBudget; spent++ {
		if response := attempt("wrong", 0); response.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status=%d, want 401", spent, response.Code)
		}
	}
	want := map[string]int{account: passwordAttemptBudget - 1, source: passwordAttemptBudget - 1}
	if got := counts(); !maps.Equal(got, want) {
		t.Fatalf("counts=%v, want %v", got, want)
	}
	windows := fmt.Sprintf("%+v", request.server.passwordAttempts().windows)
	for range 2 * passwordAttemptBudget {
		response := attempt("wrong", 4096)
		boundsRequireTooLarge(t, "oversized sign-in", response.Code, response.Header(), response.Body.String())
	}
	if got := fmt.Sprintf("%+v", request.server.passwordAttempts().windows); got != windows {
		t.Fatalf("windows after oversized bodies=%s, want %s", got, windows)
	}
	// One attempt is left, so the last one still succeeds and the next is refused.
	if response := attempt(boundsPassword, 0); response.Code != http.StatusOK {
		t.Fatalf("last attempt: status=%d body=%q, want 200", response.Code, response.Body)
	}
	if response := attempt(boundsPassword, 0); response.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt over the budget: status=%d, want 429", response.Code)
	}
	if got := counts(); got[account] != passwordAttemptBudget+1 || got[source] != passwordAttemptBudget+1 {
		t.Fatalf("counts=%v, want %d for both keys", got, passwordAttemptBudget+1)
	}
}

func boundsRouteByKey(t *testing.T, key string) boundsRoute {
	t.Helper()
	for _, route := range boundsRoutes() {
		if route.key == key {
			return route
		}
	}
	t.Fatalf("no route %s", key)
	return boundsRoute{}
}

// boundsTempFiles gives the test an empty directory for temporary files and
// returns a count of the files in it.
func boundsTempFiles(t *testing.T) func() int {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return func() int {
		entries, err := os.ReadDir(dir)
		requireOKHTTP(t, err)
		return len(entries)
	}
}

// boundsHook calls seen once, when the reader before it is used up.
type boundsHook struct{ seen func() }

func (h *boundsHook) Read([]byte) (int, error) {
	if h.seen != nil {
		h.seen()
		h.seen = nil
	}
	return 0, io.EOF
}

// TestBodyBoundsWholeTails proves that bytes after a complete value or a
// complete form count toward the limit, and that a body cut at the limit is
// refused and never taken for the whole one.
func TestBodyBoundsWholeTails(t *testing.T) {
	junk := bytes.Repeat([]byte("x"), 26<<20+1)
	refuse := func(t *testing.T, label string, request boundsRequest, method string, size int64, parts ...io.Reader) {
		t.Helper()
		before := boundsJSON(t, request.rows())
		answer := request.send(t, method, io.MultiReader(parts...), size)
		boundsRequireTooLarge(t, label, answer.status, answer.header, answer.body)
		if boundsJSON(t, request.rows()) != before {
			t.Fatalf("%s: the refused request changed stored rows or events", label)
		}
	}
	accept := func(t *testing.T, label string, route boundsRoute, request boundsRequest, size int64, parts ...io.Reader) {
		t.Helper()
		before := boundsJSON(t, request.rows())
		route.requireSuccess(t, label, request.send(t, route.method(), io.MultiReader(parts...), size))
		if boundsJSON(t, request.rows()) == before {
			t.Fatalf("%s: the accepted request wrote nothing", label)
		}
	}

	t.Run("summary", func(t *testing.T) {
		route := boundsRouteByKey(t, "POST /v1/tasks/{id}/review-rounds/{round}/summaries")
		for _, declared := range []bool{true, false} {
			label := fmt.Sprintf("declared=%v", declared)
			request := route.setup(t)
			size := func(n int64) int64 {
				if declared {
					return n
				}
				return -1
			}
			tail := route.limit - int64(len(request.body))
			refuse(t, label, request, route.method(), size(route.limit+1), strings.NewReader(request.body), bytes.NewReader(junk[:tail+1]))
			accept(t, label+" at the limit", route, request, size(route.limit), strings.NewReader(request.body), bytes.NewReader(junk[:tail]))
		}
	})

	for _, key := range []string{"POST /v1/workspaces", "PUT /v1/workspaces/{workspace_id}/config", "PUT /v1/workspace/config"} {
		t.Run(key, func(t *testing.T) {
			route := boundsRouteByKey(t, key)
			for _, declared := range []bool{true, false} {
				size := func(n int64) int64 {
					if declared {
						return n
					}
					return -1
				}
				label := fmt.Sprintf("declared=%v", declared)
				request := route.setup(t)
				length := int64(len(request.body))
				// The first 2 MiB hold one complete value.
				refuse(t, label+" second value", request, route.method(), size(route.limit+length), strings.NewReader(request.body), boundsPad(route.limit-length), strings.NewReader(request.body))
				// The first 2 MiB hold the value without its last brace.
				refuse(t, label+" closing brace", request, route.method(), size(route.limit+1), strings.NewReader(request.body[:length-1]), boundsPad(route.limit-length+1), strings.NewReader("}"))
				accept(t, label+" at the limit", route, request, size(route.limit), strings.NewReader(request.body[:length-1]), boundsPad(route.limit-length), strings.NewReader("}"))
			}
		})
	}

	for _, form := range []struct {
		key, filename, media, fileTooLarge, malformed, broken string
		fileLimit                                             int64
		malformedStatus                                       int
	}{
		{"POST /v1/reference-documents", "guide.md", "text/markdown", "reference document exceeds 2 MiB or form is invalid\n", "unexpected EOF\n", "connection reset\n", maxReferenceDocumentBytes, 400},
		{"POST /v1/reference-documents/{id}/versions", "guide.md", "text/markdown", "reference document exceeds 2 MiB or form is invalid\n", "unexpected EOF\n", "connection reset\n", maxReferenceDocumentBytes, 400},
		{"POST /v1/artifacts", "note.txt", "text/plain", "artifact exceeds 25 MiB\n", "artifact exceeds 25 MiB or form is invalid\n", "artifact exceeds 25 MiB or form is invalid\n", maxArtifactBytes, 413},
	} {
		t.Run(form.key, func(t *testing.T) {
			route := boundsRouteByKey(t, form.key)
			for _, declared := range []bool{true, false} {
				label := fmt.Sprintf("declared=%v", declared)
				size := func(n int64) int64 {
					if declared {
						return n
					}
					return -1
				}
				request := route.setup(t)
				tail := route.limit - int64(len(request.body))
				refuse(t, label, request, route.method(), size(route.limit+1), strings.NewReader(request.body), bytes.NewReader(junk[:tail+1]))
				accept(t, label+" at the limit", route, request, size(route.limit), strings.NewReader(request.body), bytes.NewReader(junk[:tail]))
			}

			// The rest runs in the process, so the count of temporary files is
			// taken when the handler returns, before the HTTP server cleans up.
			files := boundsTempFiles(t)
			request := route.setup(t)
			before := boundsJSON(t, request.rows())
			head, end, _ := strings.Cut(boundsForm(map[string]string{"name": "Large"}, form.filename, form.media, "CONTENT"), "CONTENT")
			overhead := int64(len(head) + len(end))
			unclosed := strings.TrimSuffix(request.body, "--"+boundsBoundary+"--\r\n")
			for _, tc := range []struct {
				name   string
				status int
				text   string
				parts  []io.Reader
			}{
				{"file over its own limit", 413, form.fileTooLarge, []io.Reader{strings.NewReader(head), boundsPad(form.fileLimit + 1), strings.NewReader(end)}},
				{"file over the limit of the form", 413, bodyTooLargeText, []io.Reader{strings.NewReader(head), boundsPad(route.limit + 1 - overhead), strings.NewReader(end)}},
				{"file and epilogue over the limit of the form", 413, bodyTooLargeText, []io.Reader{strings.NewReader(head), boundsPad(form.fileLimit + 1), strings.NewReader(end), bytes.NewReader(junk[:route.limit-form.fileLimit-overhead])}},
				{"unclosed form", form.malformedStatus, form.malformed, []io.Reader{strings.NewReader(unclosed)}},
				{"malformed part in a body over the limit", 413, bodyTooLargeText, []io.Reader{strings.NewReader("--" + boundsBoundary + "\r\nno header\r\n\r\n"), bytes.NewReader(junk[:route.limit])}},
				{"connection lost after the form", form.malformedStatus, form.broken, []io.Reader{strings.NewReader(request.body), failingBodyReader{}}},
				{"connection lost after a large file", form.malformedStatus, form.broken, []io.Reader{strings.NewReader(head), boundsPad(form.fileLimit + 1), strings.NewReader(end), failingBodyReader{}}},
			} {
				response, read := request.serve(t, route.method(), io.MultiReader(tc.parts...), -1)
				if response.Code != tc.status || response.Body.String() != tc.text {
					t.Fatalf("%s: status=%d body=%.300q, want %d %q", tc.name, response.Code, response.Body, tc.status, tc.text)
				}
				if read > route.limit+1 {
					t.Fatalf("%s: the handler read %d bytes, want at most %d", tc.name, read, route.limit+1)
				}
				if left := files(); left != 0 {
					t.Fatalf("%s: %d temporary files remain", tc.name, left)
				}
			}
			if boundsJSON(t, request.rows()) != before {
				t.Fatal("a refused form changed stored rows or events")
			}
			response, _ := request.serve(t, route.method(), strings.NewReader(request.body), -1)
			if response.Code != route.status || boundsJSON(t, request.rows()) == before {
				t.Fatalf("valid form: status=%d body=%.300q, want %d and a write", response.Code, response.Body, route.status)
			}
			if left := files(); left != 0 {
				t.Fatalf("valid form: %d temporary files remain", left)
			}
		})
	}

	// A file part over 25 MiB goes to a temporary file. The body reader sees
	// that file while the epilogue is read, and the refusal removes it.
	t.Run("spilled file", func(t *testing.T) {
		files := boundsTempFiles(t)
		route := boundsRouteByKey(t, "POST /v1/artifacts")
		request := route.setup(t)
		head, end, _ := strings.Cut(boundsForm(nil, "note.txt", "text/plain", "CONTENT"), "CONTENT")
		spilled := 0
		response, _ := request.serve(t, http.MethodPost, io.MultiReader(strings.NewReader(head), boundsPad(maxArtifactBytes+1), strings.NewReader(end),
			bytes.NewReader(junk[:8<<10]), &boundsHook{seen: func() { spilled = files() }}, bytes.NewReader(junk[:1<<20])), -1)
		boundsRequireTooLarge(t, "spilled file", response.Code, response.Header(), response.Body.String())
		if spilled != 1 {
			t.Fatalf("%d temporary files during the epilogue, want 1", spilled)
		}
		if left := files(); left != 0 {
			t.Fatalf("%d temporary files remain after the refusal", left)
		}
	})

	// With one byte of memory, the parser puts every file in a temporary file.
	// A success leaves that file to the caller and a refusal removes it.
	t.Run("parser", func(t *testing.T) {
		files := boundsTempFiles(t)
		body := boundsForm(nil, "note.txt", "text/plain", "A note.")
		parse := func(limit int64) (*http.Request, error) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body+"tail"))
			request.ContentLength = -1
			request.Header.Set("Content-Type", "multipart/form-data; boundary="+boundsBoundary)
			return request, parseWholeForm(httptest.NewRecorder(), request, limit, 1)
		}
		parsed, err := parse(int64(len(body)) + 4)
		if err != nil || files() != 1 {
			t.Fatalf("form at the limit: err=%v, %d temporary files, want 1", err, files())
		}
		requireOKHTTP(t, parsed.MultipartForm.RemoveAll())
		if _, err = parse(int64(len(body)) + 3); err != errBodyTooLarge || files() != 0 {
			t.Fatalf("form over the limit: err=%v, %d temporary files, want none", err, files())
		}
	})
}

// boundsInputs are the bodies whose answers a limit must not change. Each
// function returns the body for one valid request body.
var boundsInputs = []struct {
	name string
	body func(string) string
}{
	{"empty", func(string) string { return "" }},
	{"malformed", func(string) string { return `{` }},
	{"null", func(string) string { return `null` }},
	{"unknown field", func(valid string) string { return `{"unknown_field":1,` + valid[1:] }},
	{"repeated field", func(valid string) string {
		field, _, _ := strings.Cut(valid[1:], ":")
		return `{` + field + `:null,` + valid[1:]
	}},
	{"second value", func(valid string) string { return valid + ` {}` }},
	{"trailing text", func(valid string) string { return valid + ` x` }},
}

// TestBodyBoundsReaderParity proves that the limit changed nothing else. Every
// check before the body still answers first and reads no byte of it. Every
// body within the limit keeps its answer.
func TestBodyBoundsReaderParity(t *testing.T) {
	viewer := func(t *testing.T, r *boundsRequest) {
		t.Helper()
		st := r.server.Store.(store.Backend)
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
		owner, err := st.VerifyPersonalAccessToken(ctx, boundsOwnerToken)
		requireOKHTTP(t, err)
		f := &boundsFixture{t: t, st: st, ctx: ctx, owner: owner}
		user, err := st.ProvisionIdentityUser(ctx, "viewer@example.test", "Viewer")
		requireOKHTTP(t, err)
		_, err = st.GrantWorkspaceRole(f.ownerContext(), user.Email, "demo", core.WorkspaceRoleViewer)
		requireOKHTTP(t, err)
		token, err := st.IssueOwnPersonalAccessToken(store.WithActor(ctx, store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "viewer")
		requireOKHTTP(t, err)
		r.header["Authorization"] = "Bearer " + token.Value
	}
	set := func(change func(*Server)) func(*testing.T, *boundsRequest) {
		return func(_ *testing.T, r *boundsRequest) { change(r.server) }
	}
	drop := func(header string) func(*testing.T, *boundsRequest) {
		return func(_ *testing.T, r *boundsRequest) { delete(r.header, header) }
	}
	path := func(old, next string) func(*testing.T, *boundsRequest) {
		return func(_ *testing.T, r *boundsRequest) { r.path = strings.Replace(r.path, old, next, 1) }
	}
	bearer := func(_ *testing.T, r *boundsRequest) {
		r.header = map[string]string{"Authorization": "Bearer " + boundsOwnerToken}
	}
	type check struct {
		name   string
		change func(*testing.T, *boundsRequest)
		status int
		text   string
	}
	noSignIn := check{"no sign-in service", set(func(s *Server) { s.InvitationSessions = nil }), 404, "sign-in unavailable\n"}
	noMonitor := check{"no monitor", set(func(s *Server) { s.Monitor = nil }), 501, "monitor is not configured\n"}
	noOrders := check{"no work-order service", set(func(s *Server) { s.WorkOrders = nil }), 503, "work-order service unavailable\n"}
	token := func(value string) func(*testing.T, *boundsRequest) {
		return func(_ *testing.T, r *boundsRequest) { r.header["Authorization"] = "Bearer " + value }
	}
	noProof := check{"no session proof", drop("X-Conveyor-CSRF"), 403, "CSRF proof required\n"}
	noOrigin := check{"no origin", drop("Origin"), 403, "invalid request origin\n"}
	noSession := check{"access token", bearer, 400, "session required\n"}
	config := []check{
		{"no configuration store", set(func(s *Server) { s.ConfigStore = nil }), 404, "workspace config unavailable\n"},
		{"no If-Match", drop("If-Match"), 428, `"error":"if_match_required"`},
	}
	messages := []check{
		{"no planning service", set(func(s *Server) { s.Planning = nil }), 503, "planning service unavailable\n"},
		{"unknown session", path("session-bounds", "session-missing"), 404, "session-missing"},
	}
	checks := map[string][]check{
		"POST /v1/sign-in/redeem":                             {noSignIn},
		"POST /v1/sign-in/password":                           {noSignIn, noProof, noOrigin},
		"POST /v1/users":                                      {{"no account service", set(func(s *Server) { s.IdentityProvisioner = nil }), 404, "user provisioning unavailable\n"}},
		"POST /v1/tokens":                                     {{"no token service", set(func(s *Server) { s.PersonalTokens = nil }), 404, "personal access tokens unavailable\n"}},
		"POST /v1/monitor/observations":                       {noMonitor},
		"POST /v1/monitor/drift/{id}/resolve":                 {noMonitor},
		"POST /v1/workspaces":                                 {{"no deployment", set(func(s *Server) { s.Deployment = nil }), 404, "workspace creation unavailable\n"}},
		"PUT /v1/workspaces/{workspace_id}/config":            config,
		"PUT /v1/workspace/config":                            config,
		"PUT /v1/me":                                          {{"no profile service", set(func(s *Server) { s.OwnProfiles = nil }), 404, "profile unavailable\n"}, noProof, noOrigin, noSession},
		"POST /v1/password":                                   {noProof, noOrigin, noSession},
		"POST /v1/planning-sessions/{id}/messages":            messages,
		"POST /v1/planning-sessions/{id}/chat":                messages,
		"POST /v1/work-orders/{id}/verification/{operation}":  {{"unknown operation", path("prepare-verification", "guess-verification"), 404, "404 page not found\n"}},
		"POST /v1/artifacts/{id}/metadata-repair":             {{"no named workspace", path("?workspace_id=demo", ""), 400, "workspace_id is required for artifact metadata repair\n"}},
		"POST /v1/tasks/{id}/review-round/seats":              {noOrders, {"role without the capability", token("contributor-token"), 404, canonicalWorkspaceNotFoundBody()}},
		"POST /v1/tasks/{id}/review-rounds/{round}/summaries": {noOrders, {"role without the capability", token("pat-usr_viewer"), 404, canonicalWorkspaceNotFoundBody()}, {"round is not a number", path("/review-rounds/1/", "/review-rounds/one/"), 400, "invalid_argument: review round must be an integer\n"}},
	}
	for _, route := range boundsRoutes() {
		t.Run("checks "+route.key, func(t *testing.T) {
			oversized := func(r boundsRequest, method string) (*httptest.ResponseRecorder, int64) {
				return r.serve(t, method, io.MultiReader(strings.NewReader(r.body), boundsPad(route.limit)), -1)
			}
			all := checks[route.key]
			probe := route.setup(t)
			if probe.header["Authorization"] != "" {
				all = append([]check{{"no credential", drop("Authorization"), 401, "unauthorized\n"}}, all...)
			}
			if _, backend := probe.server.Store.(store.Backend); backend && (strings.Contains(probe.path, "workspace_id=demo") || strings.HasPrefix(probe.path, "/v1/workspaces/demo/")) {
				all = append([]check{{"role without the capability", viewer, 404, canonicalWorkspaceNotFoundBody()}}, all...)
			}
			if strings.HasPrefix(route.key, "POST /mcp") {
				response, read := oversized(probe, http.MethodGet)
				if response.Code != http.StatusMethodNotAllowed || response.Body.String() != "method not allowed\n" || read != 0 {
					t.Fatalf("GET: status=%d body=%.300q read=%d", response.Code, response.Body, read)
				}
			}
			if len(all) == 0 {
				t.Fatal("the route has no check before its body")
			}
			for _, check := range all {
				request := route.setup(t)
				check.change(t, &request)
				response, read := oversized(request, route.method())
				if response.Code != check.status || !strings.Contains(response.Body.String(), check.text) {
					t.Fatalf("%s: status=%d body=%.300q, want %d %q", check.name, response.Code, response.Body, check.status, check.text)
				}
				if read != 0 {
					t.Fatalf("%s: the handler read %d bytes before the check", check.name, read)
				}
			}
			response, read := oversized(probe, route.method())
			boundsRequireTooLarge(t, "admitted", response.Code, response.Header(), response.Body.String())
			if read != route.limit+1 {
				t.Fatalf("admitted: the handler read %d bytes, want %d", read, route.limit+1)
			}
		})
		if route.form {
			continue
		}
		t.Run("answers "+route.key, func(t *testing.T) {
			// A successful answer holds new IDs, so only its status is compared.
			answer := func(body func(string) io.Reader, length func(string) int64) string {
				request := route.setup(t)
				response, _ := request.serve(t, route.method(), body(request.body), length(request.body))
				if response.Code < 300 && !strings.HasPrefix(response.Body.String(), `{"jsonrpc":"2.0","error"`) {
					return fmt.Sprint(response.Code)
				}
				return fmt.Sprintf("%d %s", response.Code, strings.TrimSpace(response.Body.String()))
			}
			want := boundsAnswers[route.key]
			if len(want) != len(boundsInputs)+1 {
				t.Errorf("%s has %d recorded answers, want %d", route.key, len(want), len(boundsInputs)+1)
				want = make([]string, len(boundsInputs)+1)
			}
			for i, input := range boundsInputs {
				got := answer(func(valid string) io.Reader { return strings.NewReader(input.body(valid)) }, func(valid string) int64 { return int64(len(input.body(valid))) })
				if got != want[i] {
					t.Errorf("answer %d %s: got %q, want %q", i, input.name, got, want[i])
				}
			}
			unknown := func(string) int64 { return -1 }
			unreadable := answer(func(string) io.Reader { return failingBodyReader{} }, unknown)
			if unreadable != want[len(boundsInputs)] {
				t.Errorf("answer %d unreadable: got %q, want %q", len(boundsInputs), unreadable, want[len(boundsInputs)])
			}
			// The whole body is read first, so a connection that breaks after a
			// complete value is refused like any other broken one.
			if got := answer(func(valid string) io.Reader { return io.MultiReader(strings.NewReader(valid), failingBodyReader{}) }, unknown); got != unreadable {
				t.Errorf("broken after a complete value: got %q, want %q", got, unreadable)
			}
		})
	}

	t.Run("empty chunked abandon", func(t *testing.T) {
		request := boundsRouteByKey(t, "POST /v1/planning-sessions/{id}/abandon").setup(t)
		if response, _ := request.serve(t, http.MethodPost, strings.NewReader(""), -1); response.Code != 400 || response.Body.String() != "EOF\n" {
			t.Fatalf("status=%d body=%q, want 400 EOF", response.Code, response.Body)
		}
	})

	// Admission can refresh the caller's own cookie before the body is read.
	t.Run("refreshed session", func(t *testing.T) {
		request := boundsRouteByKey(t, "PUT /v1/me").setup(t)
		request.server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
			ID: "ses_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession, SessionExpiresAt: time.Now().Add(time.Hour),
		}}
		request.header["Cookie"] = dashboardSessionCookie + "=same-value"
		response, _ := request.serve(t, http.MethodPut, io.MultiReader(strings.NewReader(request.body), boundsPad(4096)), -1)
		cookies := response.Result().Cookies()
		if response.Code != 413 || len(cookies) != 1 || cookies[0].Name != dashboardSessionCookie || cookies[0].Value != "same-value" {
			t.Fatalf("status=%d with %d cookies, want 413 and the caller's own cookie", response.Code, len(cookies))
		}
	})
}

// boundsAnswers holds the answer to each input of boundsInputs and to an
// unreadable body, as the routes gave them before their bodies were bounded.
var boundsAnswers = map[string][]string{
	"POST /v1/sign-in/redeem": {
		`422 {"error":"validation_failed","fields":[{"field":"token","message":"token is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"token","message":"token is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"token","message":"token is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"token","message":"token is required"}]}`,
		"200",
		"200",
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"token","message":"token is required"}]}`,
	},
	"POST /v1/users": {
		`422 {"error":"validation_failed","fields":[{"field":"user","message":"must be valid JSON with only email and display_name fields"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"user","message":"must be valid JSON with only email and display_name fields"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"email","message":"must be a valid email address"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"user","message":"must be valid JSON with only email and display_name fields"}]}`,
		"200",
		"200",
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"user","message":"must be valid JSON with only email and display_name fields"}]}`,
	},
	"POST /v1/workspaces/{workspace_id}/members": {
		`422 {"error":"validation_failed","fields":[{"field":"membership","message":"EOF"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"membership","message":"unexpected EOF"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"membership","message":"email must be a valid normalized address"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"membership","message":"json: unknown field \"unknown_field\""}]}`,
		"201",
		"201",
		"201",
		`422 {"error":"validation_failed","fields":[{"field":"membership","message":"connection reset"}]}`,
	},
	"POST /v1/tokens": {
		`422 {"error":"validation_failed","fields":[{"field":"label","message":"EOF"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"label","message":"unexpected EOF"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"label","message":"label is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"label","message":"json: unknown field \"unknown_field\""}]}`,
		"201",
		"201",
		"201",
		`422 {"error":"validation_failed","fields":[{"field":"label","message":"connection reset"}]}`,
	},
	"POST /v1/requirements/{id}/versions/{version}/confirm": {
		"200",
		"400 invalid dismissal note: unexpected EOF",
		"200",
		"200",
		"200",
		"400 dismissal note body must contain one JSON object",
		"400 dismissal note body must contain one JSON object",
		"400 invalid dismissal note: connection reset",
	},
	"POST /v1/requirements/{id}/versions/{version}/dismiss": {
		"200",
		"400 invalid dismissal note: unexpected EOF",
		"200",
		"200",
		"200",
		"400 dismissal note body must contain one JSON object",
		"400 dismissal note body must contain one JSON object",
		"400 invalid dismissal note: connection reset",
	},
	"POST /v1/system-designs/{id}/versions/{version}/confirm": {
		"200",
		"400 invalid dismissal note: unexpected EOF",
		"200",
		"200",
		"200",
		"400 dismissal note body must contain one JSON object",
		"400 dismissal note body must contain one JSON object",
		"400 invalid dismissal note: connection reset",
	},
	"POST /v1/system-designs/{id}/versions/{version}/dismiss": {
		"200",
		"400 invalid dismissal note: unexpected EOF",
		"200",
		"200",
		"200",
		"400 dismissal note body must contain one JSON object",
		"400 dismissal note body must contain one JSON object",
		"400 invalid dismissal note: connection reset",
	},
	"POST /v1/monitor/observations": {
		"400 EOF",
		"400 unexpected EOF",
		"500 observe signal: repository, supported kind, occurrence_id, and source_url are required",
		"202",
		"202",
		"202",
		"202",
		"400 connection reset",
	},
	"POST /v1/monitor/drift/{id}/resolve": {
		"400 EOF",
		"400 unexpected EOF",
		`409 unsupported audited reconciliation outcome ""`,
		"200",
		"200",
		"200",
		"200",
		"400 connection reset",
	},
	"POST /v1/planning-sessions/{id}/abandon": {
		"200",
		"400 unexpected EOF",
		"200",
		"200",
		"200",
		"200",
		"200",
		"400 connection reset",
	},
	"POST /v1/requirements/{id}/archive": {
		"200",
		"400 unexpected EOF",
		"200",
		"200",
		"200",
		"200",
		"200",
		"400 connection reset",
	},
	"POST /v1/system-designs/{id}/archive": {
		"200",
		"400 unexpected EOF",
		"200",
		"200",
		"200",
		"200",
		"200",
		"400 connection reset",
	},
	"POST /v1/requirements": {
		"400 invalid JSON body",
		"400 invalid JSON body",
		"400 requirement id and title are required",
		"201",
		"201",
		"201",
		"201",
		"400 invalid JSON body",
	},
	"POST /v1/requirements/{id}/versions": {
		"400 invalid JSON body",
		"400 invalid JSON body",
		"400 requirement document requires prose",
		"201",
		"201",
		"201",
		"201",
		"400 invalid JSON body",
	},
	"POST /v1/system-designs": {
		"400 invalid JSON body",
		"400 invalid JSON body",
		"400 system design id, title, and category are required",
		"201",
		"201",
		"201",
		"201",
		"400 invalid JSON body",
	},
	"POST /v1/system-designs/{id}/versions": {
		"400 invalid JSON body",
		"400 invalid JSON body",
		"400 invalid system design content",
		"201",
		"201",
		"201",
		"201",
		"400 invalid JSON body",
	},
	"POST /v1/decisions": {
		"400 invalid JSON body",
		"400 invalid JSON body",
		"400 decision statement, context, and alternatives_rejected are required",
		"201",
		"201",
		"201",
		"201",
		"400 invalid JSON body",
	},
	"POST /v1/workspaces": {
		`422 {"error":"validation_failed","fields":[{"field":"workspace","message":"unexpected end of JSON input"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"workspace","message":"unexpected end of JSON input"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"id","message":"id must be a lowercase slug of 1-63 letters, digits, or hyphens"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"workspace","message":"json: unknown field \"unknown_field\""}]}`,
		"201",
		`422 {"error":"validation_failed","fields":[{"field":"workspace","message":"invalid character '{' after top-level value"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"workspace","message":"invalid character 'x' after top-level value"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"workspace","message":"connection reset"}]}`,
	},
	"PUT /v1/workspaces/{workspace_id}/config": {
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"unexpected end of JSON input"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"unexpected end of JSON input"}]}`,
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"json: unknown field \"unknown_field\""}]}`,
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"invalid character '{' after top-level value"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"invalid character 'x' after top-level value"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"connection reset"}]}`,
	},
	"PUT /v1/workspace/config": {
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"unexpected end of JSON input"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"unexpected end of JSON input"}]}`,
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"json: unknown field \"unknown_field\""}]}`,
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"invalid character '{' after top-level value"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"invalid character 'x' after top-level value"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"document","message":"connection reset"}]}`,
	},
	"POST /v1/sign-in/password": {
		`422 {"error":"validation_failed","fields":[{"field":"credentials","message":"email and password are required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"credentials","message":"email and password are required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"credentials","message":"email and password are required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"credentials","message":"email and password are required"}]}`,
		"200",
		"200",
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"credentials","message":"email and password are required"}]}`,
	},
	"PUT /v1/me": {
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"valid display name input is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"valid display name input is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"display name is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"valid display name input is required"}]}`,
		"200",
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"request body must contain one JSON object"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"request body must contain one JSON object"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"display_name","message":"valid display name input is required"}]}`,
	},
	"POST /v1/password": {
		`422 {"error":"validation_failed","fields":[{"field":"password","message":"valid password input is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"password","message":"valid password input is required"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"new_password","message":"password must contain between 12 and 1024 bytes"}]}`,
		`422 {"error":"validation_failed","fields":[{"field":"password","message":"valid password input is required"}]}`,
		"204",
		"204",
		"204",
		`422 {"error":"validation_failed","fields":[{"field":"password","message":"valid password input is required"}]}`,
	},
	"POST /v1/work-orders/{id}/context-refresh": {
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
		"400 invalid context refresh arguments",
	},
	"POST /v1/planning-sessions": {
		"400 EOF",
		"400 unexpected EOF",
		"201",
		"201",
		"201",
		"201",
		"201",
		"400 connection reset",
	},
	"POST /v1/planning-sessions/{id}/messages": {
		"400 EOF",
		"400 unexpected EOF",
		"400 planning chat requires non-empty text content",
		"200",
		"200",
		"200",
		"200",
		"400 connection reset",
	},
	"POST /v1/planning-sessions/{id}/chat": {
		"400 EOF",
		"400 unexpected EOF",
		"400 planning chat requires non-empty text content",
		"200",
		"200",
		"200",
		"200",
		"400 connection reset",
	},
	"POST /mcp": {
		`200 {"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}`,
		`200 {"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}`,
		`200 {"jsonrpc":"2.0","error":{"code":-32601,"message":"method not found"}}`,
		"200",
		"200",
		"200",
		"200",
		`200 {"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}`,
	},
	"POST /mcp tools/call": {
		`200 {"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}`,
		`200 {"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}`,
		`200 {"jsonrpc":"2.0","error":{"code":-32601,"message":"method not found"}}`,
		"200",
		"200",
		"200",
		"200",
		`200 {"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}`,
	},
	"POST /v1/work-orders/{id}/verification/{operation}": {
		`400 {"error":"verification_json","message":"The request body is not one valid verification request object.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send one valid JSON object for the verification request."}}`,
		`400 {"error":"verification_json","message":"The request body is not one valid verification request object.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send one valid JSON object for the verification request."}}`,
		`400 {"error":"verification_json","message":"The request body is not one valid verification request object.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send one valid JSON object for the verification request."}}`,
		`400 {"error":"verification_request_shape","message":"the tool's input schema defines no property with this name; remove it or correct its spelling.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Compare the call with the tool's input schema from tools/list: send every required property, use the listed JSON types and values, and omit properties the schema does not define."},"code":"verification_request_shape","field":"unknown_field","rule":"the tool's input schema defines no property with this name; remove it or correct its spelling.","remedy":"Compare the call with the tool's input schema from tools/list: send every required property, use the listed JSON types and values, and omit properties the schema does not define."}`,
		`400 {"error":"verification_json","message":"The request body is not one valid verification request object.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send one valid JSON object for the verification request."}}`,
		`400 {"error":"verification_json","message":"The request body is not one valid verification request object.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send one valid JSON object for the verification request."}}`,
		`400 {"error":"verification_json","message":"The request body is not one valid verification request object.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send one valid JSON object for the verification request."}}`,
		`400 {"error":"verification_body","message":"Conveyor cannot read the request body, or it is larger than 8 MiB.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"this_agent","text":"Send a readable request body of 8 MiB or less."}}`,
	},
	"POST /v1/tasks/{id}/verification/observations": {
		"400 invalid verification request",
		"400 invalid verification request",
		"400 invalid verification request",
		"400 invalid verification request",
		"400 invalid verification request",
		"400 invalid verification request",
		"400 invalid verification request",
		"400 invalid verification request",
	},
	"POST /v1/artifacts/{id}/metadata-repair": {
		"400 invalid repair request: EOF",
		"400 invalid repair request: unexpected EOF",
		"400 invalid artifact metadata repair: artifact, expected old type, canonical supported image type and request_id required",
		`400 invalid repair request: json: unknown field "unknown_field"`,
		"200",
		"400 repair request must contain one JSON object",
		"400 repair request must contain one JSON object",
		"400 invalid repair request: connection reset",
	},
	"POST /v1/tasks/{id}/review-round/seats": {
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: body must be one {request_id, reason, add} JSON object: EOF"}`,
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: body must be one {request_id, reason, add} JSON object: unexpected EOF"}`,
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: add must be an integer"}`,
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: body must be one {request_id, reason, add} JSON object: json: unknown field \"unknown_field\""}`,
		"200",
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: body must be one {request_id, reason, add} JSON object"}`,
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: body must be one {request_id, reason, add} JSON object"}`,
		`400 {"error":"invalid_review_seats","message":"invalid_review_seats: body must be one {request_id, reason, add} JSON object: connection reset"}`,
	},
	"POST /v1/tasks/{id}/review-rounds/{round}/summaries": {
		"400 invalid_argument: request body is required",
		"400 invalid_argument: unexpected EOF",
		"400 review_summary_invalid: request_id is required",
		"201",
		"201",
		"201",
		"201",
		"400 invalid_argument: connection reset",
	},
}
