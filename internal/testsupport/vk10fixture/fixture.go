// Package vk10fixture drives VK-10 through the shipped CLI and authenticated
// HTTP, work-order, store and dispatcher boundaries using disposable fixtures.
package vk10fixture

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type fixture struct {
	unavailable                                  bool
	discoveryDenied                              bool
	skipped                                      bool
	t                                            *testing.T
	b                                            store.Backend
	ctx                                          context.Context
	ws, token, claimToken, root, head, base, cli string
	repoRoots                                    map[string]string
	cfg                                          *config.Config
	d                                            *dispatch.Dispatcher
	s                                            *workorder.Service
	api, forge, provider                         *httptest.Server
	task                                         core.Task
	order                                        core.WorkOrder
	snapshot                                     store.VerificationSnapshot
	coverage                                     store.VerificationCoverage
	mu                                           sync.Mutex
	uiObserved                                   bool
	uiComplete                                   bool
	uiReady                                      chan struct{}
	fail                                         bool
	pr                                           github.SubmissionPullRequest
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, root string, args ...string) []byte {
	t.Helper()
	c := exec.CommandContext(t.Context(), "git", args...)
	c.Dir = root
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=VK fixture", "GIT_AUTHOR_EMAIL=fixture@example.test", "GIT_COMMITTER_NAME=VK fixture", "GIT_COMMITTER_EMAIL=fixture@example.test"}
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, b)
	}
	return b
}

func write(t *testing.T, path string, b []byte) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, b, 0600))
}

func repository(t *testing.T, mode string) (string, string, string) {
	t.Helper()
	source := os.Getenv("CONVEYOR_VK10_SOURCE")
	if source == "" {
		t.Fatal("missing evidence: run the VK-10 Make prerequisite")
	}
	root := filepath.Join(t.TempDir(), "repository")
	must(t, os.Mkdir(root, 0700))
	git(t, root, "init", "-b", "main")
	write(t, filepath.Join(root, "fixture.txt"), []byte(core.NewTaskID()))
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "fixture: unique base")
	base := strings.TrimSpace(string(git(t, root, "rev-parse", "HEAD")))
	git(t, root, "checkout", "-b", "conveyor/fixture")
	git(t, root, "remote", "add", "origin", "https://github.com/fixture/conveyor")
	for _, path := range []string{".conveyor/kits/manifest.yaml", ".conveyor/kits/vk10-script/run.sh", ".conveyor/kits/vk10-loopback-ui/server.sh", ".conveyor/kits/vk10-loopback-ui/index.html"} {
		if mode == "absent" && strings.HasSuffix(path, "manifest.yaml") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(source, path))
		must(t, err)
		if strings.HasSuffix(path, "manifest.yaml") {
			var m verification.Manifest
			must(t, json.Unmarshal(b, &m))
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			port := listener.Addr().(*net.TCPAddr).Port
			must(t, listener.Close())
			for i := range m.Kits {
				if m.Kits[i].UI != nil {
					m.Kits[i].UI.Port = port
				}
			}
			if mode == "malformed" {
				// component-verification-service: a support outside the kit's declared pins.
				m.Kits[0].Exercises[0].Supports[0].DocumentID = "req-undeclared"
			}
			if mode == "ineligible" {
				// A kit pin newer than the authoritative version excludes the
				// kit. An older pin only adds a pin_version_drift warning
				// (component-verification-kit-contract invariant 12; DEC-111(1)).
				for i := range m.Kits {
					for j := range m.Kits[i].GoverningPins.Requirements {
						m.Kits[i].GoverningPins.Requirements[j].Version++
					}
					for j := range m.Kits[i].Exercises {
						for k := range m.Kits[i].Exercises[j].Supports {
							m.Kits[i].Exercises[j].Supports[k].Version++
						}
					}
				}
			}
			b, err = json.Marshal(m)
			must(t, err)
		}
		write(t, filepath.Join(root, path), b)
	}
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "fixture: verification kits")
	return root, base, strings.TrimSpace(string(git(t, root, "rev-parse", "HEAD")))
}

func newFixture(t *testing.T, b store.Backend, mode string) *fixture {
	t.Helper()
	cli := os.Getenv("CONVEYOR_VK10_CLI")
	if !filepath.IsAbs(cli) {
		t.Fatal("missing evidence: exact-source CLI prerequisite was not supplied")
	}
	root, base, head := repository(t, mode)
	cfg := &config.Config{Repos: []config.Repo{{Name: "conveyor", URL: "https://github.com/fixture/conveyor", GitHub: "fixture/conveyor", Base: "main"}}}
	f := initFixture(t, b, cfg, map[string]string{"fixture/conveyor": root}, root, base, head, mode != "toggle-off")
	f.cli = cli
	return f
}

func initFixture(t *testing.T, b store.Backend, cfg *config.Config, repoRoots map[string]string, root, base, head string, verifyStage bool) *fixture {
	t.Helper()
	f := &fixture{t: t, b: b, ws: "vk10-" + core.NewTaskID(), token: "fixture-pat-" + core.NewTaskID(), root: root, base: base, head: head, repoRoots: repoRoots, uiReady: make(chan struct{}, 1)}
	f.ctx = store.WithWorkspace(t.Context(), f.ws)
	f.cfg = &config.Config{Workspace: f.ws, Repos: append([]config.Repo{}, cfg.Repos...), Routing: config.Routing{Stages: map[string]config.StageRoute{}}}
	f.cfg.Execution.VerifyStage = verifyStage
	f.cfg.MaxBounces = 3
	for _, stage := range []string{"implement", "verify", "review"} {
		f.cfg.Routing.Stages[stage] = config.StageRoute{Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}
	}
	_, err := b.BootstrapWorkspaceConfig(f.ctx, f.cfg)
	must(t, err)
	_, err = b.BootstrapIdentity(f.ctx, config.FirstOperatorIdentity{OrganizationName: "Fixture", Email: "fixture@example.test", DisplayName: "Fixture operator"}, f.token)
	must(t, err)
	owner, err := b.VerifyPersonalAccessToken(f.ctx, f.token)
	must(t, err)
	f.ctx = store.WithActor(store.WithCredential(f.ctx, core.AuthenticatedCredential{ID: "fixture-pat", Kind: core.CredentialUser, Scope: core.CredentialScopeUser, OwnerUserID: owner.ID}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	// Bootstrap never heals bindings (DEC-75(4)) and the fixture workspace
	// may predate the deployment owner, so the owner is granted explicitly.
	if caller, callerErr := b.GetCallerIdentity(f.ctx, owner.ID, f.ws); callerErr != nil || caller.Role != core.WorkspaceRoleOperator {
		_, err = b.GrantWorkspaceRole(f.ctx, owner.Email, f.ws, core.WorkspaceRoleOperator)
		must(t, err)
	}
	_, rv, err := b.CreateRequirement(f.ctx, core.Requirement{ID: "req-verification-kits", Title: "Fixture verification contract"}, core.RequirementVersion{Content: "# Disposable fixture contract", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-3", Statement: "Observe the disposable API.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-3.1", Statement: "Retain the API observation."}}}}})
	must(t, err)
	_, _, err = b.ConfirmRequirementVersion(f.ctx, "req-verification-kits", rv.Version)
	must(t, err)
	content := "# Disposable VK-10 fixture\n\nVK-10: Observe the fixture.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - .conveyor/kits/**\n```"
	_, dv, err := b.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "feature-verification-kit-execution", Title: "Fixture kit execution", Category: "Feature"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
	must(t, err)
	for version := 1; version <= 5; version++ {
		if version > 1 {
			dv, err = b.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: "feature-verification-kit-execution", Content: content, Origin: core.SystemDesignOriginOperator})
			must(t, err)
		}
		_, _, err = b.ConfirmSystemDesignVersion(f.ctx, "feature-verification-kit-execution", dv.Version)
		must(t, err)
	}
	f.provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/ui-ready" {
			f.uiReady <- struct{}{}
		}
		if r.URL.Path == "/ui-done" {
			f.uiObserved = !f.fail
		}
		if r.URL.Path == "/ui-release" {
			f.uiComplete = true
		}
		observed := !f.fail
		if r.URL.Path == "/ui-status" {
			observed = f.uiObserved
		}
		if r.URL.Path == "/ui-complete" {
			observed = f.uiComplete
		}
		if r.URL.Path != "/observe" && r.URL.Path != "/ui-observe" && r.URL.Path != "/ui-status" && r.URL.Path != "/ui-done" && r.URL.Path != "/ui-release" && r.URL.Path != "/ui-complete" && r.URL.Path != "/ui-ready" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"observed": observed, "fixture": f.ws})
	}))
	t.Cleanup(f.provider.Close)
	f.forge = httptest.NewServer(http.HandlerFunc(f.serveForge))
	t.Cleanup(f.forge.Close)
	b.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{37}, 32))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	_, err = b.StoreWorkspaceGitHubApp(f.ctx, f.ws, core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "fixture", ClientID: "fixture"}, PrivateKey: private})
	must(t, err)
	_, err = b.RecordWorkspaceGitHubAppInstallation(f.ctx, f.ws, 41, 12, "fixture")
	must(t, err)
	apps := github.NewAppClient(f.forge.Client(), f.forge.URL)
	f.d = dispatch.New(b, f.cfg, nil)
	f.d.GitHubApps = apps
	f.d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{".conveyor/kits/manifest.yaml"}, nil
	}
	pk, err := pack.Load("")
	must(t, err)
	f.d.Pack = pk
	f.s = &workorder.Service{Store: b, Dispatcher: f.d, PublicURL: "https://conveyor.example", Pack: pk, ConfigProvider: func(context.Context) (*config.Config, error) { return f.cfg, nil }, WorkspaceGitHubApps: b, GitHubApps: apps}
	f.s.SubmissionPR = func(context.Context, string, string) (github.SubmissionPullRequest, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.pr, nil
	}
	f.s.SubmissionChangedPaths = f.d.ReviewChangedPaths
	f.s.ReviewTarget = func(context.Context, string, string) (github.ReviewTarget, error) {
		return github.ReviewTarget{Number: f.pr.Number, URL: f.pr.URL, HeadSHA: f.head, BaseSHA: f.base}, nil
	}
	f.s.ReviewPRDescription = func(context.Context, string, string) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.pr.Body, nil
	}
	f.s.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		return string(git(t, f.root, "diff", f.base, f.head)), nil
	}
	f.s.ReconcileSubmissionPR = func(_ context.Context, _ string, _ github.SubmissionPullRequest, body string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.pr.Body = body
		return nil
	}
	forgeCall := apps.Runner("fixture-installation-token", github.AppIdentity(f.ws))
	f.d.ReadVerificationPR = func(ctx context.Context, repo string, number int) (github.VerificationPullRequest, error) {
		var pr github.VerificationPullRequest
		data, err := forgeCall(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d", repo, number))
		if err == nil {
			err = json.Unmarshal(data, &pr)
		}
		return pr, err
	}
	f.d.WriteVerificationPR = func(ctx context.Context, repo string, number int, body string) error {
		_, err := forgeCall(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d", repo, number), "--method", "PATCH", "-f", "body="+body)
		return err
	}

	server := httpapi.NewServer(b)
	server.WorkOrders, server.Workspaces, server.Workspace = f.s, b, f.ws
	server.ConfigProvider = f.s.ConfigProvider
	f.api = httptest.NewServer(server.Handler())
	t.Cleanup(f.api.Close)
	f.task = core.Task{ID: core.NewTaskID(), Workspace: f.ws, Repo: "conveyor", Title: "VK-10 disposable fixture", Branch: "conveyor/fixture", BaseBranch: "main", State: core.TaskQueued, NextStage: core.StageImplement, MergeApproval: true, CreatedAt: time.Now().UTC()}
	f.task.SetupContract.VerifyStage = verifyStage
	f.task.SetupContract.MaxBounces = 3
	must(t, b.CreateTaskWithDependenciesAndContext(f.ctx, f.task, nil, store.TaskContextInput{RequirementIDs: []string{"req-verification-kits"}, DesignIDs: []string{"feature-verification-kit-execution"}}))
	f.pr.Number, f.pr.URL, f.pr.Head.Ref, f.pr.Head.SHA, f.pr.Base.Ref, f.pr.Base.SHA = 42, "https://github.com/fixture/conveyor/pull/42", f.task.Branch, f.head, "main", f.base
	return f
}

func (f *fixture) serveForge(w http.ResponseWriter, r *http.Request) {
	var value any
	switch {
	case r.URL.Path == "/repos/fixture/conveyor/pulls/42":
		if r.Header.Get("Authorization") != "Bearer fixture-installation-token" {
			http.Error(w, "fixture token required", 401)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == "PATCH" {
			var update struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				http.Error(w, "invalid body", 400)
				return
			}
			f.pr.Body = update.Body
		}
		value = f.pr
	case r.URL.Path == "/app/installations/12":
		value = map[string]any{"id": 12, "app_id": 41, "account": map[string]string{"login": "fixture"}}
	case r.URL.Path == "/app/installations/12/access_tokens":
		value = map[string]any{"token": "fixture-installation-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)}
	case r.URL.Path == "/installation/repositories":
		slugs := []string{"fixture/conveyor"}
		if len(f.repoRoots) > 0 {
			slugs = make([]string, 0, len(f.repoRoots))
			for slug := range f.repoRoots {
				slugs = append(slugs, slug)
			}
			sort.Strings(slugs)
		}
		repos := make([]map[string]string, 0, len(slugs))
		for _, slug := range slugs {
			repos = append(repos, map[string]string{"full_name": slug})
		}
		value = map[string]any{"repositories": repos}
	default:
		repoRoot, kind, arg, ok := f.forgeGitRepo(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch kind {
		case "commits":
			value = map[string]any{"sha": arg, "tree": map[string]string{"sha": strings.TrimSpace(string(git(f.t, repoRoot, "rev-parse", arg+"^{tree}")))}}
		case "trees":
			f.mu.Lock()
			denied := f.discoveryDenied
			f.mu.Unlock()
			if denied {
				http.Error(w, "fixture App lacks access", 403)
				return
			}
			entries := []map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(string(git(f.t, repoRoot, "ls-tree", "-r", "-t", arg))), "\n") {
				if line == "" {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) != 4 {
					http.Error(w, "invalid tree", 500)
					return
				}
				entries = append(entries, map[string]string{"mode": fields[0], "type": fields[1], "sha": fields[2], "path": fields[3]})
			}
			value = map[string]any{"sha": arg, "truncated": false, "tree": entries}
		case "blobs":
			b := git(f.t, repoRoot, "cat-file", "blob", arg)
			value = map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(b), "size": len(b)}
		default:
			http.NotFound(w, r)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(value)
}

func (f *fixture) forgeGitRepo(urlPath string) (repoRoot, kind, arg string, ok bool) {
	trimmed, found := strings.CutPrefix(urlPath, "/repos/")
	if !found {
		return "", "", "", false
	}
	parts := strings.SplitN(trimmed, "/", 5)
	if len(parts) != 5 || parts[2] != "git" {
		return "", "", "", false
	}
	slug := parts[0] + "/" + parts[1]
	if len(f.repoRoots) > 0 {
		repoRoot, ok = f.repoRoots[slug]
		return repoRoot, parts[3], parts[4], ok
	}
	if slug == "fixture/conveyor" {
		return f.root, parts[3], parts[4], true
	}
	return "", "", "", false
}

func (f *fixture) rpc(name string, input any, out any) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	args := map[string]any{}
	if input != nil {
		if err = json.Unmarshal(raw, &args); err != nil {
			return err
		}
	}
	args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = f.ws, f.order.ID, f.order.SessionID, f.claimToken
	body := core.JSONPayload(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	req, err := http.NewRequestWithContext(f.t.Context(), "POST", f.api.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := f.api.Client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("%s HTTP %d: %s", name, res.StatusCode, b)
	}
	var response struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err = json.Unmarshal(b, &response); err != nil {
		return err
	}
	if len(response.Result.Content) != 1 {
		return fmt.Errorf("%s invalid response: %s", name, b)
	}
	text := response.Result.Content[0].Text
	if response.Result.IsError {
		return fmt.Errorf("%s: %s", name, text)
	}
	if out != nil {
		reflect.ValueOf(out).Elem().SetZero()
		return json.Unmarshal([]byte(text), out)
	}
	return nil
}

func (f *fixture) claim(stage core.Stage) {
	f.t.Helper()
	must(f.t, f.d.DispatchNow(f.ctx, f.task.ID))
	orders, err := f.b.ListTaskWorkOrders(f.ctx, f.task.ID)
	must(f.t, err)
	for _, o := range orders {
		if o.Stage == stage && o.State == core.WorkOrderQueued {
			f.order = o
			f.order.SessionID = "fixture-" + core.NewTaskID()
			f.claimToken = "fixture-claim-" + core.NewTaskID()
			must(f.t, f.rpc("claim_work_order", map[string]any{"lease_seconds": 3600}, &f.order))
			return
		}
	}
	f.t.Fatalf("missing queued %s order: %+v", stage, orders)
}

func (f *fixture) rest(method, path string, input, out any) error {
	b := core.JSONPayload(input)
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.api.URL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("X-Workspace-ID", f.ws)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Conveyor-CSRF", "1")
	res, err := f.api.Client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err = io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d: %s", path, res.StatusCode, b)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (f *fixture) refresh() {
	f.t.Helper()
	must(f.t, f.rpc("get_verification_context", workorder.VerificationContextRequest{ContextID: f.snapshot.Contexts[0].ID}, &f.snapshot))
}

func (f *fixture) prepareRunner() (string, string, string) {
	t := f.t
	vc := f.snapshot.Contexts[0]
	inputs := map[string]any{}
	all := []core.VerificationSubject{}
	for _, selection := range f.snapshot.Selections {
		for _, s := range selection.Subjects {
			all = append(all, s.Subject)
		}
	}
	f.coverage = store.VerificationCoverage{ObligationIDs: []string{}, Justification: "The two fixture kits observe the same disposable API.", Sources: []store.VerificationCoverageSource{}}
	if len(all) == 0 {
		data, err := os.ReadFile(filepath.Join(os.Getenv("CONVEYOR_VK10_SOURCE"), ".conveyor/kits/manifest.yaml"))
		must(t, err)
		var m verification.Manifest
		must(t, json.Unmarshal(data, &m))
		contract := m.Kits[0].Exercises[0]
		contract.Argv = []string{"sh", ".conveyor/kits/vk10-script/run.sh"}
		if f.skipped {
			contract.Argv = []string{"true"}
		} // A skipped integration emits no required observations.
		if f.unavailable {
			contract.Argv = []string{"vk10-unavailable-integration"}
		}
		version := 1
		for _, pin := range vc.GoverningPins {
			if pin.DocumentID == "req-verification-kits" {
				version = pin.Version
			}
		}
		contract.Supports[0].Version = version
		var receipt store.VerificationReceipt
		must(t, f.rpc("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: vc.ID, ObligationID: "ordinary", Description: "Ordinary API observation remains required without eligible kits.", Sources: []workorder.VerificationSource{{DocumentID: "req-verification-kits", Version: version, SectionID: "AC-3.1"}}, Contract: contract}, &receipt))
		all = append(all, core.VerificationSubject{Kind: "ordinary", ObligationID: "ordinary", ContractDigest: receipt.Digest})
		f.coverage.ObligationIDs = []string{"ordinary"}
		f.coverage.Justification = "No eligible kits; the sourced ordinary API check remains required."
	}
	for _, p := range vc.GoverningPins {
		// The fixture design has no level-two heading, so its outline id is s0.
		section := "s0"
		if p.Kind == "requirement" {
			section = "AC-3.1"
		}
		f.coverage.Sources = append(f.coverage.Sources, store.VerificationCoverageSource{Source: store.VerificationCoverageReference{DocumentID: p.DocumentID, Version: p.Version, SectionID: section}, Disposition: "covered", Explanation: "Inspect current fixture API observations.", Subjects: all})
	}
	// The live verify claim is the server authority, so no grant precedes
	// the run. The local kit_permissions record supplies only the fixture's
	// network target; the UI's operator interaction needs no local record
	// (DEC-175(2), (3)).
	network := core.VerificationPermission{Kind: "network", Binding: "fixture", Target: f.provider.URL}
	for _, s := range all {
		inputs[core.VerificationOperationSubject(s)] = map[string]string{"context": vc.ID}
	}
	f.refresh()
	dir := t.TempDir()
	coveragePath, inputsPath, configPath := filepath.Join(dir, "coverage.json"), filepath.Join(dir, "inputs.json"), filepath.Join(dir, "config.yaml")
	write(t, coveragePath, core.JSONPayload(f.coverage))
	write(t, inputsPath, core.JSONPayload(inputs))
	bindings := []config.KitPermissionGrant{{Server: f.api.URL, Workspace: f.ws, Repository: "conveyor", Binding: "fixture", Actions: []verification.VerificationPermission{network}}}
	write(t, configPath, core.JSONPayload(map[string]any{"kit_permissions": bindings}))
	_, err := config.LoadClient(configPath, nil)
	must(t, err)
	return coveragePath, inputsPath, configPath
}

// unavailableToolchain covers toolchain preflight (component-verification-runner):
// an entrypoint missing from the
// default search path fails toolchain preflight without an attempt, evidence
// or operation. A verification_toolchains record naming a directory with that
// entrypoint lets the same claim run it.
func (f *fixture) unavailableToolchain(coveragePath, inputsPath, configPath string) {
	t := f.t
	out, err := f.runner(coveragePath, inputsPath, configPath, false).CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("toolchain preflight refused")) || !bytes.Contains(out, []byte("verification_toolchains")) {
		t.Fatalf("missing entrypoint passed toolchain preflight: %v %s", err, out)
	}
	f.refresh()
	if len(f.snapshot.Attempts) != 0 || len(f.snapshot.Evidence) != 0 || len(f.snapshot.Operations) != 0 {
		t.Fatalf("toolchain preflight consumed work: %+v", f.snapshot.Attempts)
	}
	if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil); err == nil {
		t.Fatal("unstarted subject passed")
	}
	bin := t.TempDir()
	must(t, os.WriteFile(filepath.Join(bin, "vk10-unavailable-integration"), []byte("#!/bin/sh\nexec sh .conveyor/kits/vk10-script/run.sh \"$@\"\n"), 0700))
	search := []string{bin}
	for _, dir := range []string{"/usr/local/bin", "/usr/bin", "/bin"} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			search = append(search, dir)
		}
	}
	data, err := os.ReadFile(configPath)
	must(t, err)
	var document map[string]any
	must(t, json.Unmarshal(data, &document))
	document["verification_toolchains"] = []config.VerificationToolchain{{Server: f.api.URL, Workspace: f.ws, Repository: "conveyor", SearchPaths: search}}
	write(t, configPath, core.JSONPayload(document))
	_, err = config.LoadClient(configPath, nil)
	must(t, err)
	if out, err := f.runner(coveragePath, inputsPath, configPath, false).CombinedOutput(); err != nil {
		t.Fatalf("configured toolchain CLI: %v: %s", err, out)
	}
	f.refresh()
	if len(f.snapshot.Attempts) != 1 || f.snapshot.Attempts[0].State != "succeeded" || f.snapshot.Attempts[0].Environment.Attributes["toolchain_scope"] != "configured" {
		t.Fatalf("configured toolchain attempt: %+v", f.snapshot.Attempts)
	}
	must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil))
	f.review()
}

func (f *fixture) runner(coveragePath, inputsPath, configPath string, ui bool, extra ...string) *exec.Cmd {
	args := []string{"--server", f.api.URL, "--workspace", f.ws, "kit", "verify", f.task.ID, "--config", configPath, "--coverage", coveragePath, "--inputs", inputsPath, "--context-id", f.snapshot.Contexts[0].ID, "--attempt-root", filepath.Join(f.t.TempDir(), "attempts")}
	if ui {
		args = append(args, "--ui")
	}
	args = append(args, extra...)
	c := exec.CommandContext(f.t.Context(), f.cli, args...)
	c.Dir = f.root
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.t.TempDir(), "CONVEYOR_ADDR=" + f.api.URL, "CONVEYOR_API_TOKEN=" + f.token, "CONVEYOR_WORK_ORDER_ID=" + f.order.ID, "CONVEYOR_SESSION_ID=" + f.order.SessionID, "CONVEYOR_CLIENT_TOKEN=" + f.claimToken}
	return c
}

func (f *fixture) browser() []byte {
	t := f.t
	b, err := os.ReadFile(filepath.Join(f.root, ".conveyor/kits/manifest.yaml"))
	must(t, err)
	var m verification.Manifest
	must(t, json.Unmarshal(b, &m))
	port := m.Kits[1].UI.Port
	shot := filepath.Join(t.TempDir(), "capture.png")
	program := `const {chromium}=require('playwright');
(async()=>{ const browser=await chromium.launch({headless:true}); try {
const page=await browser.newPage();
const url=process.argv[1];
await page.goto(url);
for(const expected of ['conveyor','vk10-loopback-ui','req-verification-kits v1','feature-verification-kit-execution v5',process.argv[4]])
 if(!(await page.locator('body').innerText()).includes(expected))throw Error('missing UI identity '+expected);
await page.keyboard.press('Tab');
if(await page.locator('#observe').evaluate(e=>e!==document.activeElement))throw Error('keyboard control unavailable');
await page.keyboard.press('Enter');
await page.locator('#result[data-observed="true"]').waitFor();
await page.screenshot({path:process.argv[2]});
await page.request.get(process.argv[3]+'/ui-done');
}finally{await browser.close()}})().catch(e=>{console.error(e);process.exit(1)});`
	// Resolve Playwright's installed cache before giving the browser a fresh
	// HOME. CI normally uses the platform cache without an explicit override.
	browserCache := os.Getenv("PLAYWRIGHT_BROWSERS_PATH")
	if browserCache == "" {
		cache, err := os.UserCacheDir()
		must(t, err)
		browserCache = filepath.Join(cache, "ms-playwright")
	}
	c := exec.CommandContext(t.Context(), "node", "-e", program, fmt.Sprintf("http://127.0.0.1:%d", port), shot, f.provider.URL, f.snapshot.Contexts[0].ID)
	c.Dir = filepath.Join(os.Getenv("CONVEYOR_VK10_SOURCE"), "web")
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "PLAYWRIGHT_BROWSERS_PATH=" + browserCache, "TMPDIR=" + os.Getenv("TMPDIR")}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("missing browser evidence: %v: %s", err, out)
	}
	b, err = os.ReadFile(shot)
	must(t, err)
	return b
}

func (f *fixture) addCaptures(png []byte) {
	t := f.t
	f.refresh()
	var template core.VerificationEvidence
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		f.refresh()
		for _, e := range f.snapshot.Evidence {
			if e.Envelope.Subject.KitID == "vk10-loopback-ui" {
				template = e.Envelope
				break
			}
		}
		if template.ID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if template.ID == "" {
		t.Fatal("UI evidence unavailable")
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(png))
	index := 0
	request := workorder.VerificationArtifactRequest{ContextID: template.ContextID, RunID: template.RunID, UploadID: "screenshot-" + template.RunID, Index: &index, Content: png}
	must(t, f.rpc("upload_verification_artifact", request, nil))
	request.Index, request.Content = nil, nil
	request.Finalize = &workorder.VerificationArtifactFinalize{Name: "vk10.png", ContentType: "image/png", SizeBytes: int64(len(png)), SHA256: hash, SanitationRecord: "Disposable fixture UI contains only fixture identity and API observations.", MaskingAttestation: "No production identities, credentials or provider data are rendered."}
	must(t, f.rpc("upload_verification_artifact", request, nil))
	template.ID, template.SubmissionKey, template.Type = template.RunID+"-visual", "visual", "visual_capture"
	template.CapturedAt = time.Now().UTC().Format(time.RFC3339Nano)
	template.CapturedBy = core.VerificationCaptureActor{Identity: "playwright-fixture", Kind: "tool", Version: "repository-lockfile", Attribution: "self_reported"}
	template.Artifacts = []core.VerificationArtifactReference{{ArtifactID: hash, SHA256: hash, MediaType: "image/png"}}
	template.Payload = core.JSONPayload(core.VisualCapturePayload{Artifact: core.VerificationReference{ArtifactID: hash, SHA256: hash}, MediaType: "image/png", CaptureTool: "Playwright Chromium", Target: "VK-10 loopback UI", CapturedAt: template.CapturedAt})
	req := workorder.VerificationEvidenceRequest{ContextID: template.ContextID, RunID: template.RunID, SubmissionKey: "visual", Evidence: []json.RawMessage{core.JSONPayload(template)}}
	var first, second store.VerificationReceipt
	must(t, f.rpc("submit_verification_evidence", req, &first))
	must(t, f.rpc("submit_verification_evidence", req, &second))
	if first.ID != second.ID {
		t.Fatal("evidence retry changed identity")
	}
	must(t, f.rest("POST", "/v1/tasks/"+f.task.ID+"/verification/observations?workspace_id="+f.ws, store.VerificationOperatorObservation{ContextID: template.ContextID, RunID: template.RunID, Key: "operator-fixture", Fact: "Fixture operator records the browser observation, without accepting the task.", Supporting: []core.VerificationReference{{EvidenceID: template.ID}}}, nil))
	f.refresh()
	types := map[string]bool{}
	for _, record := range f.snapshot.Evidence {
		e := record.Envelope
		types[e.Type] = true
		if e.WorkspaceID != f.ws || e.TaskID != f.task.ID || e.WorkOrderID != f.order.ID || e.WorkOrderAttemptID != f.order.AttemptID || e.ContextID != template.ContextID || e.Revisions[0].SHA != f.head {
			t.Fatal("evidence lost exact provenance")
		}
		if e.Type == "assertion_result" {
			var assertion core.AssertionResultPayload
			must(t, json.Unmarshal(e.Payload, &assertion))
			for _, ref := range assertion.Supporting {
				var support store.VerificationEvidenceRecord
				must(t, f.rpc("read_verification_evidence", workorder.VerificationReadRequest{ContextID: e.ContextID, EvidenceID: ref.EvidenceID}, &support))
				if support.Envelope.RunID != e.RunID {
					t.Fatal("assertion support belongs to another run")
				}
			}
		}
		var read store.VerificationEvidenceRecord
		must(t, f.rpc("read_verification_evidence", workorder.VerificationReadRequest{ContextID: e.ContextID, EvidenceID: e.ID}, &read))
		var before, after any
		must(t, json.Unmarshal(core.JSONPayload(e), &before))
		must(t, json.Unmarshal(core.JSONPayload(read.Envelope), &after))
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("evidence read changed envelope: before=%s after=%s", core.JSONPayload(e), core.JSONPayload(read.Envelope))
		}
	}
	for _, kind := range []string{"api_exchange", "state_observation", "assertion_result", "execution_report", "visual_capture", "operator_observation"} {
		if !types[kind] {
			t.Fatalf("missing %s", kind)
		}
	}
	var artifact struct {
		Content  []byte `json:"content"`
		Complete bool   `json:"complete"`
	}
	must(t, f.rpc("read_verification_evidence", workorder.VerificationReadRequest{ContextID: template.ContextID, EvidenceID: template.ID, ArtifactID: hash}, &artifact))
	if !artifact.Complete || !bytes.Equal(artifact.Content, png) {
		t.Fatal("artifact readback or hash mismatch")
	}
}

func (f *fixture) checkEvidencePages() {
	t := f.t
	f.refresh()
	// Exercise the paginated dashboard read boundary independently of MCP.
	seen := map[string]bool{}
	cursor := ""
	for {
		var page store.VerificationReadPage
		path := "/v1/tasks/" + f.task.ID + "/verification/contexts/" + f.snapshot.Contexts[0].ID + "/evidence?workspace_id=" + f.ws + "&limit=2"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		must(t, f.rest("GET", path, nil, &page))
		for _, item := range page.Items {
			if seen[item.ID] {
				t.Fatal("duplicate evidence page item")
			}
			seen[item.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		if page.NextCursor == cursor {
			t.Fatal("evidence cursor did not advance")
		}
		cursor = page.NextCursor
	}
	if len(seen) != len(f.snapshot.Evidence) {
		t.Fatal("dashboard pagination lost evidence")
	}
}

func (f *fixture) publish() {
	args := queue.VerificationPublicationArgs{WorkspaceID: f.ws, Repository: "fixture/conveyor", PullRequestNumber: 42}
	for _, r := range f.d.Registrations(nil) {
		if r.Kind == args.Kind() {
			job := queue.Job{WorkspaceID: f.ws, ID: "vk10-publication", Args: core.JSONPayload(args), Attempt: 1, MaxAttempts: 5}
			must(f.t, r.Handle(f.ctx, job))
			f.mu.Lock()
			before := f.pr.Body
			f.mu.Unlock()
			must(f.t, r.Handle(f.ctx, job))
			f.mu.Lock()
			after := f.pr.Body
			f.mu.Unlock()
			if before != after || !strings.Contains(after, "conveyor:verification") {
				f.t.Fatalf("publication not marked or idempotent: %s", after)
			}
			var publications store.VerificationReadPage
			must(f.t, f.rest("GET", "/v1/tasks/"+f.task.ID+"/verification/contexts/"+f.snapshot.Contexts[0].ID+"/publications?workspace_id="+f.ws, nil, &publications))
			if len(publications.Items) == 0 {
				f.t.Fatal("publication durable status missing")
			}
			current := 0
			for _, item := range publications.Items {
				var metadata map[string]string
				must(f.t, json.Unmarshal(item.Metadata, &metadata))
				if metadata["current"] == "true" {
					current++
					if item.State != "published" || metadata["head_sha"] != f.head {
						f.t.Fatalf("current publication state: %+v", item)
					}
				}
			}
			if current != 1 {
				f.t.Fatalf("current publication count: %d", current)
			}
			if !strings.Contains(after, f.head) {
				f.t.Fatal("publication lost source revision")
			}
			return
		}
	}
	f.t.Fatal("publication worker unavailable")
}

func (f *fixture) review(changes ...bool) {
	t := f.t
	verifyOrder := f.order
	f.claim(core.StageReview)
	if f.order.ID == verifyOrder.ID || f.order.AttemptID == verifyOrder.AttemptID {
		t.Fatal("review reused verify identity")
	}
	var contract workorder.Context
	must(t, f.rpc("get_work_order", nil, &contract))
	if contract.Order.HeadSHA != f.head {
		t.Fatal("review did not bind verified head")
	}
	// The review claim learns the sealed context from its own contract and
	// reads it through its own claim (component-verification-service;
	// req-verification-kits AC-4.2, AC-8.3). After a bounce the new review
	// order names the new head's context.
	if contract.Order.VerificationContextID == "" || contract.Order.VerificationContextID != f.snapshot.Contexts[0].ID {
		t.Fatalf("review contract names context %q, want the sealed context %q", contract.Order.VerificationContextID, f.snapshot.Contexts[0].ID)
	}
	must(t, f.rpc("get_verification_context", workorder.VerificationContextRequest{ContextID: contract.Order.VerificationContextID}, &f.snapshot))
	vc := f.snapshot.Contexts[0]
	if vc.SealedAt == nil || vc.Result == nil {
		t.Fatal("review lacks sealed result")
	}
	a := &core.VerificationAssessment{ContextIDs: []string{vc.ID}, RunIDs: []string{}, EvidenceIDs: []string{}, Mappings: []core.VerificationAssessmentMapping{}}
	for _, run := range f.snapshot.Attempts {
		a.RunIDs = append(a.RunIDs, run.ID)
	}
	for _, e := range f.snapshot.Evidence {
		a.EvidenceIDs = append(a.EvidenceIDs, e.Envelope.ID)
	}
	for _, pin := range vc.GoverningPins {
		ac := ""
		if pin.Kind == "requirement" {
			ac = "AC-3.1"
		}
		a.Mappings = append(a.Mappings, core.VerificationAssessmentMapping{DocumentID: pin.DocumentID, Version: pin.Version, AcceptanceCriterionID: ac, EvidenceIDs: a.EvidenceIDs, Assessment: "Fixture reviewer inspected the sealed current observations."})
	}
	yes, no := true, false
	review := pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "Fixture reviewer inspected sealed evidence.", VerificationAssessment: a,
		RequirementCitations: &core.RequirementCitationAssessment{Applicable: true, CitedIDs: []string{"REQ-3", "AC-3.1"}, UnknownIDs: []string{}, UnservedIDs: []string{}, Conflicts: []string{}},
		DoneCriteriaCoverage: &core.DoneCriteriaAssessment{Applicable: false, Summary: "Fixture has no execution plan.", Satisfied: []string{}, Unsatisfied: []string{}, Unverified: []string{}, Conflicts: []string{}},
		GovernanceAssessment: &core.GovernanceAssessment{DesignApplicable: &yes, DecisionCitable: &no, CitedIDs: []string{"feature-verification-kit-execution"}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{}}}
	if len(changes) > 0 && changes[0] {
		review.Verdict = "changes_requested"
		review.ReasonCode = "tests"
		review.Feedback = "Fixture requires a new source revision and fresh verification."
		review.Findings = []core.ReviewFinding{{
			Severity:     core.FindingSeverityP2,
			Problem:      "fixture requires new source revision",
			RequestedFix: "push a new source revision and re-verify",
		}}
	}
	if err := f.rpc("submit_review_verdict", review, nil); err != nil {
		actual, getErr := f.b.GetWorkOrder(f.ctx, f.order.ID)
		must(t, getErr)
		t.Fatalf("%v; context scope=%q base=%q head=%s; review scope=%q base=%q head=%s", err, vc.ReviewScope, vc.BaselineSHA, vc.Revisions[0].SHA, actual.ReviewScope, actual.BaselineSHA, actual.HeadSHA)
	}
	events, err := f.b.ListEvents(f.ctx, f.task.ID)
	must(t, err)
	found := false
	for _, e := range events {
		if strings.Contains(string(e.Payload), vc.ID) && strings.Contains(string(e.Payload), "verification_assessment") {
			if e.ActorID == "" {
				t.Fatal("review decision lost actor attribution")
			}
			found = true
		}
	}
	if !found {
		t.Fatal("review decision lost sealed evidence references")
	}
}

func (f *fixture) runUI(coverage, inputs, cfg string) {
	t := f.t
	c := f.runner(coverage, inputs, cfg, true)
	var output bytes.Buffer
	c.Stdout = &output
	c.Stderr = &output
	must(t, c.Start())
	done := false
	t.Cleanup(func() {
		if !done {
			_ = c.Process.Kill()
			_ = c.Wait()
			t.Logf("CLI output: %s", output.String())
		}
	})
	select {
	case <-f.uiReady:
	case <-time.After(30 * time.Second):
		t.Fatal("loopback UI did not start")
	case <-t.Context().Done():
		t.Fatal("loopback UI startup cancelled")
	}
	capture := f.browser()
	f.addCaptures(capture)
	f.mu.Lock()
	f.uiComplete = true
	f.mu.Unlock()
	err := c.Wait()
	done = true
	if err != nil {
		t.Fatalf("CLI: %v: %s", err, output.String())
	}
	f.checkEvidencePages()
}

// Run executes the same scenario adapter against an isolated backend.
func Run(t *testing.T, factory func(*testing.T) store.Backend) {
	t.Helper()
	t.Run("Primary", func(t *testing.T) {
		// Exercise CI's unset-override path even when the local gate uses an
		// explicit task cache. The link targets this gate's prepared browser.
		if cache := os.Getenv("PLAYWRIGHT_BROWSERS_PATH"); runtime.GOOS == "linux" && filepath.IsAbs(cache) {
			platformCache := t.TempDir()
			must(t, os.Symlink(cache, filepath.Join(platformCache, "ms-playwright")))
			t.Setenv("XDG_CACHE_HOME", platformCache)
			t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")
		}
		f := newFixture(t, factory(t), "primary")
		f.claim(core.StageImplement)
		must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
		f.claim(core.StageVerify)
		must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "scenario"}, &f.snapshot))
		if len(f.snapshot.Contexts) != 1 || len(f.snapshot.Selections) != 1 || len(f.snapshot.Selections[0].Subjects) != 2 {
			t.Fatalf("kit discovery: %+v", f.snapshot)
		}
		orders, err := f.b.ListTaskWorkOrders(f.ctx, f.task.ID)
		must(t, err)
		for _, order := range orders {
			if order.Stage == core.StageReview {
				t.Fatal("review order created before verification")
			}
		}
		coverage, inputs, cfg := f.prepareRunner()
		if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil); err == nil {
			t.Fatal("review admitted before exercises")
		}
		f.runUI(coverage, inputs, cfg)
		must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil))
		f.publish()
		old := f.snapshot
		f.review(true)
		f.claim(core.StageImplement)
		write(t, filepath.Join(f.root, "fixture.txt"), []byte(core.NewTaskID()))
		git(t, f.root, "add", ".")
		git(t, f.root, "commit", "-m", "fixture: next revision")
		f.head = strings.TrimSpace(string(git(t, f.root, "rev-parse", "HEAD")))
		f.mu.Lock()
		f.pr.Head.SHA = f.head
		f.uiObserved = false
		f.uiComplete = false
		f.mu.Unlock()
		must(t, f.rpc("submit_for_review", map[string]any{
			"head_sha": f.head,
			"finding_dispositions": []core.FindingDisposition{{
				FindingID: "F-1-1-1",
				Status:    core.FindingDispositionFixed,
				CommitSHA: f.head,
				Evidence:  "fixture: next revision",
				Rationale: "pushed new source revision",
			}},
		}, nil))
		f.claim(core.StageVerify)
		must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "new-head"}, &f.snapshot))
		if f.snapshot.Contexts[0].ID == old.Contexts[0].ID || f.snapshot.Contexts[0].Revisions[0].SHA == old.Contexts[0].Revisions[0].SHA {
			t.Fatal("new head reused old context")
		}
		if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: old.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil); err == nil {
			t.Fatal("old seal satisfied new head")
		}
		e := old.Evidence[0].Envelope
		if err := f.rpc("submit_verification_evidence", workorder.VerificationEvidenceRequest{ContextID: f.snapshot.Contexts[0].ID, RunID: e.RunID, SubmissionKey: "old-head", Evidence: []json.RawMessage{core.JSONPayload(e)}}, nil); err == nil {
			t.Fatal("old evidence accepted for new head")
		}
		coverage, inputs, cfg = f.prepareRunner()
		if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil); err == nil {
			t.Fatal("historical success satisfied fresh context")
		}
		f.runUI(coverage, inputs, cfg)
		must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil))
		f.publish()
		f.review()
	})
	for _, mode := range []string{"absent", "ineligible"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, factory(t), mode)
			f.claim(core.StageImplement)
			must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
			f.claim(core.StageVerify)
			must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "scenario"}, &f.snapshot))
			if len(f.snapshot.Selections) != 1 || len(f.snapshot.Selections[0].Subjects) != 0 || f.snapshot.Selections[0].Receipt.Invalid() {
				t.Fatal("expected valid no-kit receipt")
			}
			var discovery struct {
				State    string `json:"state"`
				Revision string `json:"revision"`
			}
			if len(f.snapshot.Contexts[0].Discovery) != 1 {
				t.Fatal("missing exact-revision discovery")
			}
			must(t, json.Unmarshal(f.snapshot.Contexts[0].Discovery[0], &discovery))
			wantState := "present"
			if mode == "absent" {
				wantState = "no_manifest"
			}
			if discovery.State != wantState || discovery.Revision != f.head {
				t.Fatalf("discovery: %+v", discovery)
			}
			if mode == "ineligible" {
				for _, kit := range f.snapshot.Selections[0].Receipt.Kits {
					if kit.Eligibility != "ineligible" || len(kit.Reasons) == 0 || kit.Reasons[0].Code != verification.ReasonPinVersionMismatch {
						t.Fatalf("missing exclusion explanation: %+v", kit)
					}
				}
			}
			coverage, inputs, cfg := f.prepareRunner()
			if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil); err == nil {
				t.Fatal("no-kit disposition bypassed ordinary check")
			}
			out, err := f.runner(coverage, inputs, cfg, false).CombinedOutput()
			if err != nil {
				t.Fatalf("ordinary CLI: %v: %s", err, out)
			}
			f.refresh()
			if len(f.snapshot.Attempts) != 1 || f.snapshot.Attempts[0].Subject.Kind != "ordinary" || f.snapshot.Attempts[0].State != "succeeded" {
				t.Fatal("ordinary attempt missing")
			}
			firstRun := f.snapshot.Attempts[0]
			if _, err := f.runner(coverage, inputs, cfg, false).CombinedOutput(); err == nil {
				t.Fatal("same start key relaunched ordinary exercise")
			}
			f.refresh()
			if len(f.snapshot.Attempts) != 1 {
				t.Fatal("replay created an attempt")
			}
			out, err = f.runner(coverage, inputs, cfg, false, "--retry-key", "fresh-read").CombinedOutput()
			if err != nil {
				t.Fatalf("safe read retry: %v: %s", err, out)
			}
			f.refresh()
			if len(f.snapshot.Attempts) != 2 {
				t.Fatal("retry did not retain both attempts")
			}
			foundOld, foundNew := false, false
			for _, run := range f.snapshot.Attempts {
				if run.ID == firstRun.ID {
					foundOld = run.State == firstRun.State
				} else {
					foundNew = run.State == "succeeded"
				}
			}
			if !foundOld || !foundNew {
				t.Fatal("retry lost history or fresh success")
			}
			must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil))
			f.review()
		})
	}
	for _, mode := range []string{"FailedExercise", "UnavailableIntegration", "SkippedIntegration"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, factory(t), "absent")
			f.claim(core.StageImplement)
			must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
			f.claim(core.StageVerify)
			must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "control"}, &f.snapshot))
			f.unavailable = mode == "UnavailableIntegration"
			f.skipped = mode == "SkippedIntegration"
			f.mu.Lock()
			f.fail = !f.unavailable && !f.skipped
			f.mu.Unlock()
			coverage, inputs, cfg := f.prepareRunner()
			if f.unavailable {
				f.unavailableToolchain(coverage, inputs, cfg)
				return
			}
			out, err := f.runner(coverage, inputs, cfg, false).CombinedOutput()
			if err == nil {
				t.Fatalf("skipped or failed exercise passed: %s", out)
			}
			f.refresh()
			if len(f.snapshot.Attempts) != 1 {
				t.Fatalf("expected one attempt: %+v", f.snapshot.Attempts)
			}
			oldRun := f.snapshot.Attempts[0]
			if f.skipped {
				for _, item := range f.snapshot.Evidence {
					if item.Envelope.Type != "execution_report" {
						t.Fatal("skipped integration fabricated observations")
					}
				}
			}
			outcome := "feedback"
			expected := "failed"
			if f.skipped {
				outcome = "operator_action_required"
				expected = "waiting"
			}
			if oldRun.State != expected {
				t.Fatalf("outcome=%s expected=%s", oldRun.State, expected)
			}
			if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil); err == nil {
				t.Fatal("missing or failed evidence passed")
			}
			submission := workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: outcome, Coverage: f.coverage, Feedback: "Fixture exercise requires correction or restoration of its unavailable integration."}
			if outcome == "operator_action_required" {
				// component-verification-service: a checkpoint names the operator act.
				submission.RequiredAction = "Restore the fixture integration, then recover the verify order."
			}
			must(t, f.rpc("submit_verification", submission, nil))
			task, err := f.b.GetTask(f.ctx, f.task.ID)
			must(t, err)
			if f.skipped {
				if task.NextStage != core.StageVerify {
					t.Fatal("blocked exercise advanced")
				}
				orders, err := f.b.ListTaskWorkOrders(f.ctx, f.task.ID)
				must(t, err)
				for _, o := range orders {
					if o.Stage == core.StageReview {
						t.Fatal("review started before recovery")
					}
				}
				id := f.order.ID
				if err := f.rpc("claim_work_order", map[string]any{"lease_seconds": 3600}, nil); err == nil {
					t.Fatal("blocked order reclaimed without recovery")
				}
				must(t, f.rest("POST", "/v1/work-orders/"+id+"/recover?workspace_id="+f.ws, map[string]string{"request_id": core.NewTaskID(), "direction": "Fixture integration restored; perform fresh verification."}, nil))
			} else {
				if task.NextStage != core.StageImplement {
					t.Fatal("failure did not return to implement")
				}
				f.claim(core.StageImplement)
				must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
			}
			f.skipped = false
			f.mu.Lock()
			f.fail = false
			f.mu.Unlock()
			f.claim(core.StageVerify)
			must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "recovered"}, &f.snapshot))
			coverage, inputs, cfg = f.prepareRunner()
			out, err = f.runner(coverage, inputs, cfg, false).CombinedOutput()
			if err != nil {
				t.Fatalf("recovered CLI: %v: %s", err, out)
			}
			f.refresh()
			if len(f.snapshot.Attempts) != 1 || f.snapshot.Attempts[0].ID == oldRun.ID || f.snapshot.Attempts[0].State != "succeeded" {
				t.Fatal("recovery reused prior attempt")
			}
			must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: f.coverage}, nil))
			f.review()
		})
	}
	// component-verification-service v6: no-eligible-kit feedback and checkpoints.
	notApplicable := func(f *fixture) store.VerificationCoverage {
		c := store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No eligible kit and no executable ordinary check apply.", Sources: []store.VerificationCoverageSource{}}
		for _, p := range f.snapshot.Contexts[0].GoverningPins {
			section := "s0"
			if p.Kind == "requirement" {
				section = "AC-3.1"
			}
			c.Sources = append(c.Sources, store.VerificationCoverageSource{Source: store.VerificationCoverageReference{DocumentID: p.DocumentID, Version: p.Version, SectionID: section}, Disposition: "not_applicable", Explanation: "Assessed without execution.", Subjects: []core.VerificationSubject{}})
		}
		return c
	}
	requirementVersion := func(f *fixture) int {
		for _, p := range f.snapshot.Contexts[0].GoverningPins {
			if p.DocumentID == "req-verification-kits" {
				return p.Version
			}
		}
		return 0
	}
	returnedToImplement := func(f *fixture, want string) {
		t := f.t
		task, err := f.b.GetTask(f.ctx, f.task.ID)
		must(t, err)
		if task.NextStage != core.StageImplement {
			t.Fatalf("feedback did not return to implement: %s", task.NextStage)
		}
		interventions, err := f.b.ListInterventions(f.ctx, f.task.ID)
		must(t, err)
		if len(interventions) == 0 || !strings.Contains(interventions[len(interventions)-1].Comment, want) {
			t.Fatalf("delivered feedback lacks %q: %+v", want, interventions)
		}
		// The successor implement order exists and is claimable.
		f.claim(core.StageImplement)
	}
	for _, mode := range []string{"absent", "ineligible"} {
		t.Run("PlanFeedback/"+mode, func(t *testing.T) {
			f := newFixture(t, factory(t), mode)
			f.claim(core.StageImplement)
			must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
			f.claim(core.StageVerify)
			must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "plan-feedback"}, &f.snapshot))
			coverage := notApplicable(f)
			finding := store.VerificationFinding{Source: store.VerificationCoverageReference{DocumentID: "req-verification-kits", Version: requirementVersion(f), SectionID: "AC-3.1"}, Statement: "The API observation is not retained."}
			must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "feedback", Coverage: coverage, Feedback: "AC-3.1 is unmet.", Findings: []store.VerificationFinding{finding}}, nil))
			f.refresh()
			if len(f.snapshot.Attempts) != 0 {
				t.Fatal("a finding started an attempt")
			}
			returnedToImplement(f, "AC-3.1: The API observation is not retained.")
		})
	}
	t.Run("MalformedDeclaration", func(t *testing.T) {
		f := newFixture(t, factory(t), "malformed")
		f.claim(core.StageImplement)
		must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
		f.claim(core.StageVerify)
		must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "malformed"}, &f.snapshot))
		found := false
		for _, d := range f.snapshot.Selections[0].Receipt.Diagnostics {
			if d.Path == "discovery.conveyor.manifest.kits[0].exercises[0].supports[0]" && strings.Contains(d.Message, ".conveyor/kits/manifest.yaml: kit vk10-script, exercise observe: ") && strings.Contains(d.Message, `"req-undeclared"`) {
				found = true
			}
		}
		if !found {
			t.Fatalf("declaration diagnostic lost its location: %+v", f.snapshot.Selections[0].Receipt.Diagnostics)
		}
		coverage := notApplicable(f)
		// The kit beside the broken one is frozen, so coverage maps it.
		for _, subject := range f.snapshot.Selections[0].Subjects {
			coverage.Sources[0].Disposition = "covered"
			coverage.Sources[0].Subjects = append(coverage.Sources[0].Subjects, subject.Subject)
		}
		before, err := f.b.ListEvents(f.ctx, f.task.ID)
		must(t, err)
		if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: coverage}, nil); err == nil || !strings.Contains(err.Error(), "submit_verification: verification_discovery_not_valid: ") || !strings.Contains(err.Error(), " Field: outcome. ") {
			t.Fatalf("malformed declaration passed: %v", err)
		}
		after, err := f.b.ListEvents(f.ctx, f.task.ID)
		must(t, err)
		if len(after) != len(before) {
			t.Fatal("refused success wrote events")
		}
		must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "feedback", Coverage: coverage, Feedback: "Correct the kit declaration."}, nil))
		returnedToImplement(f, "supports[0]")
	})
	t.Run("DiscoveryUnavailable", func(t *testing.T) {
		f := newFixture(t, factory(t), "absent")
		f.claim(core.StageImplement)
		must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
		f.claim(core.StageVerify)
		f.mu.Lock()
		f.discoveryDenied = true
		f.mu.Unlock()
		must(t, f.rpc("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "denied"}, &f.snapshot))
		coverage := notApplicable(f)
		if err := f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "succeeded", Coverage: coverage}, nil); err == nil {
			t.Fatal("unavailable discovery passed")
		}
		must(t, f.rpc("submit_verification", workorder.VerificationSubmitRequest{ContextID: f.snapshot.Contexts[0].ID, Outcome: "operator_action_required", Coverage: coverage, Feedback: "Discovery cannot read the repository.", RequiredAction: "Grant the GitHub App repository access, then recover the verify order."}, nil))
		task, err := f.b.GetTask(f.ctx, f.task.ID)
		must(t, err)
		order, err := f.b.GetWorkOrder(f.ctx, f.order.ID)
		must(t, err)
		if task.NextStage != core.StageVerify || !order.RetrySuppressed || order.Checkpoint == nil || order.Checkpoint.Verification == nil || order.Checkpoint.Verification.Grounds[0].Kind != store.VerificationGroundDiscoveryUnavailable {
			t.Fatalf("unavailable discovery checkpoint = %+v", order.Checkpoint)
		}
		orders, err := f.b.ListTaskWorkOrders(f.ctx, f.task.ID)
		must(t, err)
		for _, o := range orders {
			if o.Stage == core.StageReview {
				t.Fatal("review started before recovery")
			}
		}
		if err := f.rpc("claim_work_order", map[string]any{"lease_seconds": 3600}, nil); err == nil {
			t.Fatal("checkpointed order reclaimed without recovery")
		}
	})
	t.Run("ToggleOff", func(t *testing.T) {
		f := newFixture(t, factory(t), "toggle-off")
		f.claim(core.StageImplement)
		must(t, f.rpc("submit_for_review", map[string]string{"head_sha": f.head}, nil))
		f.claim(core.StageReview)
		orders, err := f.b.ListTaskWorkOrders(f.ctx, f.task.ID)
		must(t, err)
		for _, o := range orders {
			if o.Stage == core.StageVerify {
				t.Fatal("toggle-off created verify order")
			}
		}
		var summary struct {
			Current  string                                `json:"current_context_id"`
			Contexts store.VerificationReadPage            `json:"contexts"`
			Overview map[string]store.VerificationReadPage `json:"overview"`
		}
		must(t, f.rest("GET", "/v1/tasks/"+f.task.ID+"/verification?workspace_id="+f.ws, nil, &summary))
		if summary.Current != "" || len(summary.Contexts.Items) != 0 || len(summary.Overview) != 0 {
			t.Fatal("toggle-off created verification result")
		}
	})
}
