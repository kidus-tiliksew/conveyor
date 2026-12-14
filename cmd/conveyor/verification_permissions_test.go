package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type verificationCLIFixture struct {
	b                       store.Backend
	ctx                     context.Context
	orderID, contextID      string
	operatorPAT, viewerPAT  string
	subject, networkSubject core.VerificationSubject
	boundSubject            core.VerificationSubject
}

// newVerificationCLIFixture serves the real HTTP handler over local HTTP with
// a claimed verify order, a prepared context and two registered obligations.
func newVerificationCLIFixture(t *testing.T) verificationCLIFixture {
	t.Helper()
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}}}
	if _, err := b.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "verification-cli", Workspace: "demo", Repo: "repo", Title: "verification", Branch: "conveyor/cli", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: strings.Repeat("a", 40), CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	if err := b.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, CreatedAt: task.CreatedAt}
	if _, err := storetest.CreateStageWorkOrder(ctx, b, job, order); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(ctx, b, order.ID, core.WorkOrderClaim{Requirements: []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe"}}}}, ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session", ClientToken: "token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	service := &workorder.Service{Store: b, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	worker := store.WithActor(ctx, store.Actor{ID: store.UserActorID("fixture"), Role: core.ActorUser})
	call := func(name string, input any) any {
		t.Helper()
		out, err := service.Verification(worker, order.ID, "session", "token", name, core.JSONPayload(input))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	f := verificationCLIFixture{b: b, ctx: ctx, orderID: order.ID}
	f.contextID = call("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "cli"}).(store.VerificationSnapshot).Contexts[0].ID
	register := func(id string, permissions []verification.Permission) core.VerificationSubject {
		receipt := call("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: f.contextID, ObligationID: id, Description: "fixture " + id, Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: verification.Exercise{ID: id, Kind: "script", Argv: []string{"true"}, TimeoutSeconds: 1, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read only", Permissions: permissions}}).(store.VerificationReceipt)
		return core.VerificationSubject{Kind: "ordinary", ObligationID: id, ContractDigest: receipt.Digest}
	}
	f.subject = register("ordinary", nil)
	f.networkSubject = register("network", []verification.Permission{{Kind: "network", TargetBinding: "api"}})
	f.boundSubject = register("bound", []verification.Permission{{Kind: "container_use", TargetBinding: "pg"}, {Kind: "database", TargetBinding: "pg"}})
	if _, err := b.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Test", Email: "owner@example.test", DisplayName: "Owner"}, "cli-operator-token"); err != nil {
		t.Fatal(err)
	}
	f.operatorPAT = "cli-operator-token"
	owner, err := b.VerifyPersonalAccessToken(ctx, f.operatorPAT)
	if err != nil {
		t.Fatal(err)
	}
	operator := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "owner", Kind: core.CredentialUser, Scope: core.CredentialScopeUser, OwnerUserID: owner.ID}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	// Bootstrap never writes bindings (DEC-75(4)); the fixture grants the
	// deployment owner's workspace binding explicitly.
	if _, err = b.GrantWorkspaceRole(operator, owner.Email, "demo", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	viewer, err := b.ProvisionIdentityUser(operator, "viewer@example.test", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.GrantWorkspaceRole(operator, viewer.Email, "demo", core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	issued, err := b.IssueOwnPersonalAccessToken(ctx, viewer.ID, "viewer")
	if err != nil {
		t.Fatal(err)
	}
	f.viewerPAT = issued.Value
	s := httpapi.NewServer(b)
	s.Workspace = "demo"
	s.Workspaces = b
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldWorkspace, oldServer := workspaceFlag, serverFlag
	workspaceFlag, serverFlag = "", ""
	t.Cleanup(func() { workspaceFlag, serverFlag = oldWorkspace, oldServer })
	return f
}

func runVerificationCLI(t *testing.T, token, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("CONVEYOR_API_TOKEN", token)
	cmd := verificationCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"permissions"}, args...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	return out.String() + errOut.String(), err
}

// component-verification-runner: one grant issued and read back through the real handler.
func TestVerificationPermissionsCLIGrantReadBackAndRevoke(t *testing.T) {
	f := newVerificationCLIFixture(t)
	out, err := runVerificationCLI(t, f.operatorPAT, "", "inspect", f.orderID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Eligibility  eligible", "ordinary:network", f.networkSubject.ContractDigest, "action       network binding api (required; target unresolved", "Context      " + f.contextID, "Waiting for an operator grant ("} {
		if !strings.Contains(out, want) {
			t.Fatalf("inspect output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, f.operatorPAT) || strings.Contains(out, "token") {
		t.Fatalf("inspect exposed a credential:\n%s", out)
	}
	if out, err = runVerificationCLI(t, f.operatorPAT, "no\n", "grant", f.orderID, "--subject", "ordinary:network", "--action", "network:api=https://api.example.test", "--request-key", "cli-grant"); err == nil || !strings.Contains(out, "\"request_key\": \"cli-grant\"") {
		t.Fatalf("declined confirmation sent a grant: %v\n%s", err, out)
	}
	if view, _ := newClient().verificationPermissionView(f.orderID, ""); len(view.Grants) != 0 {
		t.Fatal("declined confirmation created a grant")
	}
	grantArgs := []string{"grant", f.orderID, "--subject", "ordinary:network", "--action", "network:api=https://api.example.test", "--request-key", "cli-grant", "--json"}
	out, err = runVerificationCLI(t, f.operatorPAT, "yes\n", grantArgs...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var receipt store.VerificationPermissionGrantView
	// --json keeps stdout to the receipt; the preview and prompt use stderr.
	if err = json.Unmarshal([]byte(out[:strings.Index(out, "\n")]), &receipt); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if receipt.ID == "" || receipt.Subject != f.networkSubject || receipt.ContextID != f.contextID || receipt.WorkOrderID != f.orderID || receipt.WorkOrderAttemptID == "" || len(receipt.Actions) != 1 || receipt.Actions[0].Target != "https://api.example.test:443" || !strings.HasPrefix(receipt.Actor, "user:") || len(receipt.Revisions) != 1 {
		t.Fatalf("receipt: %+v", receipt)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", append(grantArgs, "--yes")...)
	if err != nil || !strings.Contains(out, receipt.ID) {
		t.Fatalf("unchanged retry: %v\n%s", err, out)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:network", "--action", "network:api=https://other.example.test", "--request-key", "cli-grant", "--yes")
	var refusal *verificationPermissionRefusal
	if !errors.As(err, &refusal) || refusal.Reason != store.VerificationRefusalRequestConflict || !strings.Contains(err.Error(), "recovery:") {
		t.Fatalf("changed request: %v\n%s", err, out)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:ordinary", "--no-actions", "--request-key", "empty", "--yes")
	if err != nil || !strings.Contains(out, "actions      none") {
		t.Fatalf("explicit empty grant: %v\n%s", err, out)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", "revoke", f.orderID, "--grant-id", receipt.ID, "--reason", "fixture revocation", "--request-key", "cli-revoke", "--yes")
	if err != nil || !strings.Contains(out, "revoked      by user:") || !strings.Contains(out, "fixture revocation") {
		t.Fatalf("revoke: %v\n%s", err, out)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", append(grantArgs, "--yes")...)
	if !errors.As(err, &refusal) || refusal.Reason != store.VerificationRefusalGrantRevoked {
		t.Fatalf("revoked key replay: %v\n%s", err, out)
	}
}

// An automatic grant reads as workspace configuration, never as an operator
// act, and a subject without a grant is listed as waiting for one.
func TestRenderVerificationPermissionViewNamesGrantSource(t *testing.T) {
	kit := core.VerificationSubject{Kind: "kit", KitID: "smoke", KitVersion: "1", ContentDigest: strings.Repeat("d", 64), ExerciseID: "unit"}
	other := core.VerificationSubject{Kind: "kit", KitID: "other", KitVersion: "1", ContentDigest: strings.Repeat("e", 64), ExerciseID: "unit"}
	automatic := store.VerificationPermissionGrantView{ID: "ctx:auto", Subject: kit, Actor: store.VerificationAutoGrantActor, Source: store.VerificationGrantSourceAutomatic, CoversContract: true, Actions: []core.VerificationPermission{}}
	operator := store.VerificationPermissionGrantView{ID: "ctx:op", Subject: other, Actor: "user:operator", Source: store.VerificationGrantSourceOperator, Actions: []core.VerificationPermission{}}
	var out bytes.Buffer
	renderVerificationGrant(&out, automatic)
	for _, want := range []string{"actor        workspace-config", "source       automatic (workspace configuration)"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("automatic grant lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "actions      none") {
		t.Fatalf("automatic grant claims no actions:\n%s", out.String())
	}
	out.Reset()
	renderVerificationGrant(&out, operator)
	if !strings.Contains(out.String(), "source       operator") || !strings.Contains(out.String(), "actions      none") {
		t.Fatalf("operator grant:\n%s", out.String())
	}
	out.Reset()
	renderVerificationPermissionView(&out, store.VerificationPermissionView{AwaitingOperatorGrant: []core.VerificationSubject{other}})
	if !strings.Contains(out.String(), "Waiting for an operator grant (1)") || !strings.Contains(out.String(), "kit:other") {
		t.Fatalf("view omits the waiting subject:\n%s", out.String())
	}
}

func TestVerificationPermissionsCLIRefusals(t *testing.T) {
	f := newVerificationCLIFixture(t)
	if _, err := runVerificationCLI(t, f.viewerPAT, "", "inspect", f.orderID); err == nil {
		t.Fatal("viewer inspected grant projection")
	}
	out, err := runVerificationCLI(t, f.viewerPAT, "", "grant", f.orderID, "--subject", "ordinary:ordinary", "--no-actions", "--request-key", "viewer", "--yes")
	var refusal *verificationPermissionRefusal
	if !errors.As(err, &refusal) || refusal.Reason != "" || strings.Contains(out, f.contextID) {
		t.Fatalf("viewer grant: %v\n%s", err, out)
	}
	if _, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:absent", "--no-actions", "--request-key", "absent", "--yes"); err == nil || !strings.Contains(err.Error(), "not in context") {
		t.Fatalf("absent subject: %v", err)
	}
	if _, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:ordinary", "--request-key", "none", "--yes"); err == nil {
		t.Fatal("grant without an explicit action list")
	}
	t.Setenv("CONVEYOR_WORKSPACE", "foreign")
	if _, err = runVerificationCLI(t, f.operatorPAT, "", "inspect", f.orderID); err == nil {
		t.Fatal("foreign workspace inspected")
	}
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	order, err := f.b.GetWorkOrder(f.ctx, f.orderID)
	if err != nil {
		t.Fatal(err)
	}
	order.HeadSHA = strings.Repeat("b", 40)
	if err = storetest.UpdateWorkOrder(f.ctx, f.b, order, core.WorkOrderCmdRenew); err != nil {
		t.Fatal(err)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:ordinary", "--no-actions", "--request-key", "stale", "--yes")
	if !errors.As(err, &refusal) || refusal.Reason != store.VerificationRefusalHeadChanged || refusal.Recovery == "" {
		t.Fatalf("changed head: %v\n%s", err, out)
	}
	order.HeadSHA = strings.Repeat("a", 40)
	if err = storetest.UpdateWorkOrder(f.ctx, f.b, order, core.WorkOrderCmdRenew); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.ReleaseWorkerClaim(f.ctx, f.b, f.orderID, "fixture", core.WorkOrderRelease{SessionID: "session", Reason: "fixture handoff"}); err != nil {
		t.Fatal(err)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", "inspect", f.orderID)
	if err != nil || !strings.Contains(out, "Eligibility  not_claimed") || !strings.Contains(out, "Recovery:") {
		t.Fatalf("released inspect: %v\n%s", err, out)
	}
	if _, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:ordinary", "--no-actions", "--request-key", "late", "--yes"); !errors.As(err, &refusal) || refusal.Reason != store.VerificationRefusalNotClaimed {
		t.Fatalf("released grant: %v", err)
	}
}

func TestParseVerificationAction(t *testing.T) {
	for raw, want := range map[string]core.VerificationPermission{
		"network:api=https://api.example.test": {Kind: "network", Binding: "api", Target: "https://api.example.test"},
		"filesystem_write:repo=/srv/out":       {Kind: "filesystem_write", Binding: "repo", Target: "/srv/out"},
		"credential:token=CONVEYOR_KIT_SECRET": {Kind: "credential", Binding: "token", Target: "CONVEYOR_KIT_SECRET"},
		"operator_interaction:repo":            {Kind: "operator_interaction", Binding: "repo"},
	} {
		if got, err := parseVerificationAction(raw); err != nil || got != want {
			t.Fatalf("%s: %+v %v", raw, got, err)
		}
	}
	for _, raw := range []string{"network", "network:api", "operator_interaction:repo=x", ":a=b"} {
		if _, err := parseVerificationAction(raw); err == nil {
			t.Fatalf("%s accepted", raw)
		}
	}
}

// case: BC-25, BC-29, BC-30, BC-31, BC-32 (bound-container grants through the
// real handler: exact targets, the kind-naming warning, and the whole-server
// scope lines on every human surface and none in JSON)
func TestVerificationPermissionsCLIBoundContainerGrant(t *testing.T) {
	f := newVerificationCLIFixture(t)
	id := strings.Repeat("a1", 32)
	container := "container_use:pg=docker-id:" + id
	database := "database:pg=postgres://127.0.0.1:54322"
	containerScope := "Scope: container_use on pg lets the admitted kit run any command inside container"
	databaseScope := "Scope: database on pg admits every database and login on the server"
	prompt := "Send this request? Type yes to continue"
	for _, tc := range []struct {
		name     string
		actions  []string
		scopes   []string
		absent   []string
		warnings []string
	}{
		{"container only", []string{container}, []string{containerScope}, []string{databaseScope}, []string{"no database action supplied for required binding pg"}},
		{"database only", []string{database}, []string{databaseScope}, []string{containerScope}, []string{"no container_use action supplied for required binding pg"}},
		{"both", []string{container, database}, []string{containerScope, databaseScope}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"grant", f.orderID, "--subject", "ordinary:bound", "--request-key", "bound-" + tc.name}
			for _, a := range tc.actions {
				args = append(args, "--action", a)
			}
			out, err := runVerificationCLI(t, f.operatorPAT, "no\n", args...)
			if err == nil {
				t.Fatalf("declined grant sent:\n%s", out)
			}
			for _, scope := range tc.scopes {
				if strings.Count(out, scope) != 1 || strings.Index(out, scope) > strings.Index(out, prompt) {
					t.Fatalf("scope line %q not printed once before the prompt:\n%s", scope, out)
				}
			}
			for _, scope := range tc.absent {
				if strings.Contains(out, scope) {
					t.Fatalf("scope line for an absent kind:\n%s", out)
				}
			}
			for _, w := range tc.warnings {
				if !strings.Contains(out, w) {
					t.Fatalf("warning lacks %q:\n%s", w, out)
				}
			}
			for _, word := range []string{"sandbox", "confine", "isolat", "restrict", "limit"} {
				if strings.Contains(strings.ToLower(out), word) {
					t.Fatalf("scope text calls the grant a %s:\n%s", word, out)
				}
			}
		})
	}
	if view, _ := newClient().verificationPermissionView(f.orderID, ""); len(view.Grants) != 0 {
		t.Fatal("declined confirmation created a grant")
	}
	// BC-25: the request carries the actions as typed, in the order typed;
	// local validation does not canonicalize or sort them. The preview shows
	// them, and the body that reaches the server carries the same bytes.
	mysql := "database:pg=mysql://[0:0:0:0:0:0:0:1]:3307"
	out, _ := runVerificationCLI(t, f.operatorPAT, "no\n", "grant", f.orderID, "--subject", "ordinary:bound", "--action", mysql, "--action", container, "--request-key", "bound-bytes")
	typed, first := strings.Index(out, `"target": "mysql://[0:0:0:0:0:0:0:1]:3307"`), strings.Index(out, `"target": "docker-id:`+id+`"`)
	if typed < 0 || first < 0 || typed > first || strings.Contains(out, "mysql://[::1]:3307") {
		t.Fatalf("request does not carry the typed actions in order:\n%s", out)
	}
	out, err := runVerificationCLI(t, f.operatorPAT, "", "inspect", f.orderID)
	if err != nil || !strings.Contains(out, "scope        "+containerScope) || !strings.Contains(out, "scope        "+databaseScope) {
		t.Fatalf("inspect slots lack scope lines: %v\n%s", err, out)
	}
	// BC-32: --json output decodes strictly into the unchanged public types
	// and re-encodes to the same bytes, so no scope field, prose or wrapper
	// was added.
	if out, err = runVerificationCLI(t, f.operatorPAT, "", "inspect", f.orderID, "--json"); err != nil || strings.Contains(out, "Scope:") {
		t.Fatalf("JSON inspect gained scope text: %v\n%s", err, out)
	}
	assertPublicJSON(t, out, &store.VerificationPermissionView{})
	// With --yes the disclosure still prints; the human receipt repeats it.
	out, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:bound", "--action", container, "--action", database, "--request-key", "bound-yes", "--yes")
	if err != nil || strings.Count(out, containerScope) != 2 || strings.Count(out, databaseScope) != 2 {
		t.Fatalf("--yes grant scope lines: %v\n%s", err, out)
	}
	view, err := newClient().verificationPermissionView(f.orderID, "")
	if err != nil || len(view.Grants) != 1 {
		t.Fatalf("grant not read back: %v", err)
	}
	targets := map[string]string{}
	for _, a := range view.Grants[0].Actions {
		targets[a.Kind] = a.Target
	}
	if targets["container_use"] != "docker-id:"+id || targets["database"] != "postgres://127.0.0.1:54322" {
		t.Fatalf("targets changed: %v", targets)
	}
	out, err = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:bound", "--action", container, "--action", database, "--request-key", "bound-json", "--yes", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	receipt := out[:strings.Index(out, "\n")]
	if strings.Contains(receipt, "Scope:") {
		t.Fatalf("JSON receipt: %s", receipt)
	}
	assertPublicJSON(t, receipt, &store.VerificationPermissionGrantView{})
	out, err = runVerificationCLI(t, f.operatorPAT, "", "revoke", f.orderID, "--grant-id", view.Grants[0].ID, "--reason", "fixture", "--request-key", "bound-revoke", "--yes")
	if err != nil || !strings.Contains(out, containerScope) || !strings.Contains(out, databaseScope) {
		t.Fatalf("revoke receipt lacks scope lines: %v\n%s", err, out)
	}
	sent := captureVerificationPosts(t)
	_, _ = runVerificationCLI(t, f.operatorPAT, "", "grant", f.orderID, "--subject", "ordinary:bound", "--action", mysql, "--action", container, "--request-key", "bound-sent", "--yes")
	wantSent := []core.VerificationPermission{{Kind: "database", Binding: "pg", Target: "mysql://[0:0:0:0:0:0:0:1]:3307"}, {Kind: "container_use", Binding: "pg", Target: "docker-id:" + id}}
	var grants []store.VerificationPermissionRequest
	for _, body := range *sent {
		var request store.VerificationPermissionRequest
		if json.Unmarshal(body, &request) == nil && request.RequestKey == "bound-sent" {
			grants = append(grants, request)
		}
	}
	if len(grants) != 1 || !slices.Equal(grants[0].Actions, wantSent) {
		t.Fatalf("outgoing grant request actions: %+v", grants)
	}
}

// captureVerificationPosts routes the CLI through a recording proxy to the
// fixture server and returns the bodies of the requests it forwarded.
func captureVerificationPosts(t *testing.T) *[][]byte {
	t.Helper()
	target, err := url.Parse(os.Getenv("CONVEYOR_ADDR"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	bodies := &[][]byte{}
	forward := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, body)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("CONVEYOR_ADDR", proxy.URL)
	return bodies
}

// assertPublicJSON requires raw to decode into v with no unknown field and to
// equal the encoding of v byte for byte after compaction.
func assertPublicJSON(t *testing.T, raw string, v any) {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		t.Fatalf("JSON output does not match its public type: %v\n%s", err, raw)
	}
	want, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := json.Compact(&got, []byte(strings.TrimSpace(raw))); err != nil || !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("JSON output differs from its public encoding: %v\ngot  %s\nwant %s", err, got.Bytes(), want)
	}
}

// case: BC-26, BC-27 (malformed targets and the container kind refuse before
// any request; the container refusal names the kind to use instead)
func TestVerificationPermissionsCLIBoundContainerRefusals(t *testing.T) {
	t.Setenv("CONVEYOR_ADDR", "http://127.0.0.1:1")
	id := strings.Repeat("a1", 32)
	out, err := runVerificationCLI(t, "token", "", "grant", "order", "--subject", "ordinary:bound", "--action", "container:pg=docker-id:"+id, "--request-key", "bad", "--yes")
	if err == nil || !strings.Contains(err.Error(), "kind container is not accepted; use container_use:<binding>=docker-id:<full id>") {
		t.Fatalf("container kind refusal lacks its remedy: %v\n%s", err, out)
	}
	for _, action := range []string{
		"container:pg=docker-id:" + id,
		"container_use:pg=docker-id:" + id[:12],
		"container_use:pg=docker-id:" + strings.ToUpper(id),
		"container_use:pg=docker-id:pg-main",
		"container_use:pg=" + id,
		"database:pg=postgres://localhost:5432",
		"database:pg=postgres://127.0.0.1",
		"database:pg=postgres://u:p@127.0.0.1:5432",
		"database:pg=postgres://127.0.0.1:5432/db",
		"database:pg=postgres://10.0.0.5:5432",
		"database:pg=redis://127.0.0.1:6379",
		"database:pg=postgres://127.0.0.1:5432?x=1",
	} {
		out, err := runVerificationCLI(t, "token", "", "grant", "order", "--subject", "ordinary:bound", "--action", action, "--request-key", "bad", "--yes")
		if err == nil || !strings.Contains(err.Error(), "--action") || strings.Contains(out+err.Error(), "127.0.0.1:1") {
			t.Fatalf("%s: refused late or not at all: %v\n%s", action, err, out)
		}
	}
}
