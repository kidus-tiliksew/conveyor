package workorder

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// autoGrantKitManifest declares two eligible kits so a setting can name one.
const autoGrantKitManifest = `schema_version: 1
kits:
  - id: fixture
    name: Fixture
    version: "1"
    path: .conveyor/kits/fixture
    governing_pins:
      requirements: [{document_id: req-fixture, version: 1}]
      system_designs: []
    exercises:
      - id: check
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: "."
        timeout_seconds: 30
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: []
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
        evidence_outputs: []
        supports: []
  - id: other
    name: Other
    version: "1"
    path: .conveyor/kits/other
    governing_pins:
      requirements: [{document_id: req-fixture, version: 1}]
      system_designs: []
    exercises:
      - id: check
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: "."
        timeout_seconds: 30
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: []
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
        evidence_outputs: []
        supports: []
`

type autoGrantAppStore struct {
	store.WorkspaceGitHubAppStore
	credential core.WorkspaceGitHubAppCredential
}

func (s autoGrantAppStore) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	return s.credential, nil
}

// req-verification-kits REQ-11: prepare_verification grants exactly the kits
// the workspace setting names, `*` grants every selected kit, and an unset
// setting grants nothing, so every subject waits for an operator.
func TestPrepareVerificationWritesAutomaticGrantsForConfiguredKits(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	sha, tree, blob := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/12":
			fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"},"suspended_at":null}`)
		case "/app/installations/12/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fixture-secret", "expires_at": time.Now().Add(time.Hour)})
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
		case "/repos/org/repo/git/commits/" + sha:
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}})
		case "/repos/org/repo/git/trees/" + tree:
			entries := []map[string]string{{"path": ".conveyor/kits/manifest.yaml", "mode": "100644", "type": "blob", "sha": blob}}
			for _, kit := range []string{"fixture", "other"} {
				entries = append(entries, map[string]string{"path": ".conveyor/kits/" + kit, "mode": "040000", "type": "tree", "sha": tree}, map[string]string{"path": ".conveyor/kits/" + kit + "/check.sh", "mode": "100755", "type": "blob", "sha": sha})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": tree, "tree": entries})
		case "/repos/org/repo/git/blobs/" + blob:
			_ = json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(autoGrantKitManifest)), "size": len(autoGrantKitManifest)})
		default:
			t.Errorf("unexpected GitHub endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name    string
		setting map[string][]string
		granted []string
	}{
		{"unset grants nothing", nil, nil},
		{"a named kit", map[string][]string{"repo": {"fixture"}}, []string{"fixture"}},
		{"star grants every selected kit", map[string][]string{"repo": {config.VerificationAutoGrantAll}}, []string{"fixture", "other"}},
		{"another repository's setting grants nothing here", map[string][]string{"elsewhere": {"*"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerificationServiceFixture(t)
			cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}}, VerificationAutoGrant: tc.setting}
			f.s.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
			f.s.GitHubApps = githubtrigger.NewAppClient(server.Client(), server.URL)
			f.s.WorkspaceGitHubApps = autoGrantAppStore{credential: core.WorkspaceGitHubAppCredential{
				WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{WorkspaceID: "demo", AppID: 41, InstallationID: 12, Connected: true},
				PrivateKey:               private,
			}}
			snapshot := f.call(t, "prepare_verification", VerificationPrepareRequest{RequestKey: "prepare"}).(store.VerificationSnapshot)
			if len(snapshot.Selections) != 1 || len(snapshot.Selections[0].Subjects) != 2 {
				t.Fatalf("selected subjects = %+v", snapshot.Selections)
			}
			var got []string
			for _, g := range snapshot.PermissionGrants {
				if g.Source != store.VerificationGrantSourceAutomatic || g.Actor != store.VerificationAutoGrantActor || !g.CoversContract || g.Subject.Kind != "kit" {
					t.Fatalf("grant = %+v", g)
				}
				got = append(got, g.Subject.KitID)
			}
			if strings.Join(got, ",") != strings.Join(tc.granted, ",") {
				t.Fatalf("granted kits = %v, want %v", got, tc.granted)
			}
			if len(snapshot.AwaitingOperatorGrant) != 2-len(tc.granted) {
				t.Fatalf("awaiting = %+v", snapshot.AwaitingOperatorGrant)
			}
			// A replayed prepare returns the same context and writes no second grant.
			again := f.call(t, "prepare_verification", VerificationPrepareRequest{RequestKey: "prepare"}).(store.VerificationSnapshot)
			if len(again.PermissionGrants) != len(tc.granted) {
				t.Fatalf("replay grants = %d", len(again.PermissionGrants))
			}
		})
	}
}
