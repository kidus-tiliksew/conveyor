package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

func TestWorkspaceVerificationKitsFallbackDiagnostics(t *testing.T) {
	st := store.NewVolatileBackend()
	defer st.Close()

	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	cfg := &config.Config{
		Workspace: "alpha",
		Repos: []config.Repo{
			{Name: "fallback-invalid", GitHub: "org/fallback-invalid", Base: "main"},
			{Name: "fallback-missing-tree", GitHub: "org/fallback-missing-tree", Base: "main"},
			{Name: "fallback-valid", GitHub: "org/fallback-valid", Base: "main"},
		},
	}
	if _, err := st.BootstrapWorkspaceConfig(store.WithActor(t.Context(), store.SystemActor()), cfg); err != nil {
		t.Fatal(err)
	}
	reqVersion := core.RequirementVersion{
		Content:    "# req-a\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Keep req-a.\n```",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep req-a."}},
		Origin:     core.RequirementOriginOperator,
	}
	if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-a", Title: "req-a"}, reqVersion); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmRequirementVersion(ctx, "req-a", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-a", Title: "Design A", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Design A\n\n```conveyor:governs\n- repo: fallback-invalid\n  paths:\n    - internal/**\n```",
		Origin:  core.SystemDesignOriginOperator,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, "design-a", 1); err != nil {
		t.Fatal(err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	baseManifest := kitManifest(2, [2]string{"k-current", pinsYAML("{document_id: req-a, version: 1}", "{document_id: design-a, version: 1}")})
	invalidFallback := baseManifest + `fallback:
  description: Run fallback checks.
  argv: ["sh", "-c", "true"]
  cwd: .
  timeout_seconds: 0
`
	missingTreeFallback := baseManifest + `fallback:
  description: Run fallback checks.
  argv: ["./scripts/missing.sh"]
  cwd: .
  timeout_seconds: 60
`
	validFallback := baseManifest + `fallback:
  description: Run fallback checks.
  argv: ["sh", "-c", "true"]
  cwd: .
  timeout_seconds: 60
`

	repoWith := func(name, manifest string) *kitForgeRepo {
		head := fixtureSHA(name)
		return &kitForgeRepo{
			head:      head,
			manifests: map[string]string{head: manifest},
			roots:     map[string][]string{head: {".conveyor/kits/k-current"}},
		}
	}
	forge := newKitForge(t, private, map[string]*kitForgeRepo{
		"org/fallback-invalid":      repoWith("fallback-invalid", invalidFallback),
		"org/fallback-missing-tree": repoWith("fallback-missing-tree", missingTreeFallback),
		"org/fallback-valid":        repoWith("fallback-valid", validFallback),
	})

	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	if _, err := st.StoreWorkspaceGitHubApp(ctx, "alpha", core.WorkspaceGitHubAppCredential{
		WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-alpha", ClientID: "client"},
		PrivateKey:               private,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordWorkspaceGitHubAppInstallation(ctx, "alpha", 41, 12, "org"); err != nil {
		t.Fatal(err)
	}

	memberships := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha", Name: "Alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"maintainer": {"alpha": core.WorkspaceRoleMaintainer}},
	}
	server := NewServer(st)
	server.Store = kitRegistryGuardStore{Store: st, t: t}
	server.Workspaces = memberships
	server.Memberships = memberships
	server.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	server.Credentials = staticCredentialVerifier{
		"maintainer": {ID: "pat", OwnerUserID: "maintainer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	server.GitHubApps = github.NewAppClient(forge.server.Client(), forge.server.URL)

	r := httptest.NewRequest(http.MethodGet, "https://conveyor.example/v1/workspaces/alpha/verification-kits", nil)
	r.Header.Set("Authorization", "Bearer maintainer")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"fallback"`) {
		t.Fatalf("inventory response projected fallback object: %s", w.Body.String())
	}

	var body kitRegistryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byName := map[string]kitRegistryRepository{}
	for _, repo := range body.Repositories {
		byName[repo.Repository] = repo
	}

	assertCurrentKitPreserved := func(t *testing.T, repo kitRegistryRepository) {
		t.Helper()
		if len(repo.Kits) != 1 {
			t.Fatalf("%s kits = %+v, want 1 kit", repo.Repository, repo.Kits)
		}
		kit := repo.Kits[0]
		if kit.ID != "k-current" || kit.Status != "current" || len(kit.Diagnostics) != 0 || len(kit.Digest) != 64 {
			t.Fatalf("%s kit status drifted under fallback check: %+v", repo.Repository, kit)
		}
	}

	invalidEntryRepo := byName["fallback-invalid"]
	if invalidEntryRepo.State != "invalid" {
		t.Fatalf("fallback-invalid state = %q, want invalid", invalidEntryRepo.State)
	}
	wantTimeoutDiag := verification.Diagnostic{Path: "manifest.fallback.timeout_seconds", Message: "positive timeout required"}
	if !slices.Contains(invalidEntryRepo.Diagnostics, wantTimeoutDiag) {
		t.Fatalf("fallback-invalid diagnostics = %+v, want %+v", invalidEntryRepo.Diagnostics, wantTimeoutDiag)
	}
	assertCurrentKitPreserved(t, invalidEntryRepo)

	missingTreeRepo := byName["fallback-missing-tree"]
	if missingTreeRepo.State != "invalid" {
		t.Fatalf("fallback-missing-tree state = %q, want invalid", missingTreeRepo.State)
	}
	if !slices.ContainsFunc(missingTreeRepo.Diagnostics, func(d verification.Diagnostic) bool {
		return d.Path == "manifest.fallback.argv" && d.Message != ""
	}) {
		t.Fatalf("missing fallback entrypoint diagnostic: %+v", missingTreeRepo.Diagnostics)
	}
	assertCurrentKitPreserved(t, missingTreeRepo)

	validRepo := byName["fallback-valid"]
	if validRepo.State != "ok" || len(validRepo.Diagnostics) != 0 {
		t.Fatalf("fallback-valid = state %q diagnostics %+v, want ok with no diagnostics", validRepo.State, validRepo.Diagnostics)
	}
	assertCurrentKitPreserved(t, validRepo)
}
