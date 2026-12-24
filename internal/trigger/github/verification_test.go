package github_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// verificationAppFixture checks the caller's scope as every store does, so a
// discovery that drops its context fails.
type verificationAppFixture struct {
	credential core.WorkspaceGitHubAppCredential
}

func (s verificationAppFixture) GetWorkspaceGitHubAppForUse(ctx context.Context, workspace string) (core.WorkspaceGitHubAppCredential, error) {
	if err := store.CheckSecretReaderWorkspace(ctx, workspace, store.ErrNotFound); err != nil {
		return core.WorkspaceGitHubAppCredential{}, err
	}
	return s.credential, nil
}
func TestVerificationDiscoveryExactRevision(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	sha, treeSHA, blobSHA := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	manifest := `schema_version: 1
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
`
	for _, mode := range []string{"present", "no_manifest", "malformed", "permission", "unknown_revision", "truncated", "transport", "unavailable", "token_transport", "invalid_tree"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app/installations/12":
					if mode == "token_transport" {
						w.WriteHeader(503)
						return
					}
					fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"},"suspended_at":null}`)
				case "/app/installations/12/access_tokens":
					json.NewEncoder(w).Encode(map[string]any{"token": "fixture-secret", "expires_at": time.Now().Add(time.Hour)})
				case "/installation/repositories":
					if mode == "permission" {
						w.WriteHeader(403)
						return
					}
					fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
				case "/repos/org/repo/git/commits/" + sha:
					if mode == "unknown_revision" {
						w.WriteHeader(404)
						return
					}
					if mode == "transport" {
						w.WriteHeader(503)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"sha": sha, "tree": map[string]string{"sha": treeSHA}})
				case "/repos/org/repo/git/trees/" + treeSHA:
					if r.URL.Query().Get("recursive") != "1" {
						t.Error("tree not recursive")
					}
					entries := []map[string]string{}
					if mode != "no_manifest" {
						entries = append(entries, map[string]string{"path": ".conveyor/kits/manifest.yaml", "mode": "100644", "type": "blob", "sha": blobSHA}, map[string]string{"path": ".conveyor/kits/fixture", "mode": "040000", "type": "tree", "sha": treeSHA}, map[string]string{"path": ".conveyor/kits/fixture/check.sh", "mode": "100755", "type": "blob", "sha": sha})
					}
					if mode == "invalid_tree" {
						entries[0]["path"] = "../manifest.yaml"
					}
					json.NewEncoder(w).Encode(map[string]any{"sha": treeSHA, "truncated": mode == "truncated", "tree": entries})
				case "/repos/org/repo/git/blobs/" + blobSHA:
					if mode == "unavailable" {
						w.WriteHeader(404)
						return
					}
					content := manifest
					if mode == "malformed" {
						content = "schema_version: [invalid"
					}
					json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content)), "size": len(content)})
				default:
					t.Errorf("unresolved revision or unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			client := github.NewAppClient(server.Client(), server.URL)
			app := verificationAppFixture{core.WorkspaceGitHubAppCredential{PrivateKey: private}}
			app.credential.AppID = 41
			app.credential.InstallationID = 12
			app.credential.WorkspaceID = "demo"
			app.credential.Connected = true
			got := client.DiscoverVerification(store.WithWorkspace(t.Context(), "demo"), app, "demo", "org/repo", sha)
			expected := mode
			if mode == "token_transport" {
				expected = "transport"
			}
			if mode == "invalid_tree" {
				expected = "malformed"
			}
			if got.State != expected {
				t.Fatalf("state %q want %q", got.State, expected)
			}
			if mode == "present" {
				if got.ManifestHash == "" || string(got.ManifestBytes) != manifest || len(got.Trees["fixture"]) != 1 {
					t.Fatalf("snapshot incomplete: %+v", got)
				}
				receipt := verification.Evaluate(got.Manifest, verification.SelectionContext{Stage: "verify", Pins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, ManifestRevision: sha}, got.Trees)
				if receipt.Invalid() || receipt.Kits[0].Eligibility != "eligible" || receipt.Kits[0].Digest == "" {
					t.Fatalf("selection %+v", receipt)
				}
			}
		})
	}
}

func TestResolveBranchHead(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	sha := strings.Repeat("d", 40)
	for _, mode := range []string{"present", "unknown_revision", "permission", "transport", "malformed", "nested"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app/installations/12":
					fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"},"suspended_at":null}`)
				case "/app/installations/12/access_tokens":
					json.NewEncoder(w).Encode(map[string]any{"token": "fixture-secret", "expires_at": time.Now().Add(time.Hour)})
				case "/installation/repositories":
					if mode == "permission" {
						w.WriteHeader(403)
						return
					}
					fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
				case "/repos/org/repo/git/ref/heads/main", "/repos/org/repo/git/ref/heads/release/1.2":
					switch mode {
					case "unknown_revision":
						w.WriteHeader(404)
					case "transport":
						w.WriteHeader(503)
					case "malformed":
						fmt.Fprint(w, `{"object":{"sha":"not-a-sha","type":"commit"}}`)
					default:
						json.NewEncoder(w).Encode(map[string]any{"ref": "refs/heads/main", "object": map[string]string{"sha": sha, "type": "commit"}})
					}
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			client := github.NewAppClient(server.Client(), server.URL)
			app := verificationAppFixture{core.WorkspaceGitHubAppCredential{PrivateKey: private}}
			app.credential.AppID = 41
			app.credential.InstallationID = 12
			app.credential.WorkspaceID = "demo"
			app.credential.Connected = true
			branch, want, wantSHA := "main", mode, ""
			switch mode {
			case "present":
				wantSHA = sha
			case "nested":
				branch, want, wantSHA = "release/1.2", "present", sha
			case "malformed":
				want = "transport"
			}
			got, state := client.ResolveBranchHead(store.WithWorkspace(t.Context(), "demo"), app, "demo", "org/repo", branch)
			if state != want || got != wantSHA {
				t.Fatalf("got %q %q, want %q %q", got, state, wantSHA, want)
			}
		})
	}
	client := github.NewAppClient(http.DefaultClient, "http://127.0.0.1:1")
	for _, branch := range []string{"", "../main", "a b", "main?x"} {
		if _, state := client.ResolveBranchHead(t.Context(), verificationAppFixture{}, "demo", "org/repo", branch); state != "unknown_revision" {
			t.Fatalf("branch %q state %s", branch, state)
		}
	}
	if _, state := client.ResolveBranchHead(t.Context(), verificationAppFixture{}, "demo", "not-a-slug", "main"); state != "transport" {
		t.Fatalf("slug state %s", state)
	}
}

func TestVerificationDiscoveryFallback(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	sha, treeSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	manifestBlobSHA := strings.Repeat("c", 40)
	fileBlobSHA := strings.Repeat("d", 40)
	linkFileBlobSHA := strings.Repeat("e", 40)
	linkDirBlobSHA := strings.Repeat("f", 40)
	const baseV2 = `schema_version: 2
kits:
  - id: fixture
    name: Fixture
    description: Runs fixture check.
    version: "1"
    path: .conveyor/kits/fixture
    governing_pins:
      requirements: [{document_id: req-fixture, version: 1}]
      system_designs: []
    exercises:
      - id: check
        description: Runs check script.
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: "."
        timeout_seconds: 30
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: [{id: ok, description: Exits cleanly.}]
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
        evidence_outputs: []
        supports: []
`
	cases := []struct {
		name         string
		argv         string
		cwd          string
		extraEntries []map[string]string
		wantState    string
		wantDiagPath string
		wantDigest   string
	}{
		{
			name: "valid committed script",
			argv: `[./scripts/fallback.sh, --changed]`,
			cwd:  ".",
			extraEntries: []map[string]string{
				{"path": "scripts", "mode": "040000", "type": "tree", "sha": treeSHA},
				{"path": "scripts/fallback.sh", "mode": "100755", "type": "blob", "sha": fileBlobSHA},
			},
			wantState:  "present",
			wantDigest: "e76b0d30c83b5d0ab504a7d039da3677f46c9b04328bc4e9075e2981bc9023a5", // TestFallbackDigestGolden
		},
		{
			name: "valid PATH invocation in committed dir",
			argv: `["go", "test"]`,
			cwd:  "tools",
			extraEntries: []map[string]string{
				{"path": "tools", "mode": "040000", "type": "tree", "sha": treeSHA},
			},
			wantState: "present",
		},
		{
			name: "uncommitted or ignored script absent from tree",
			argv: `["./scripts/missing.sh"]`,
			cwd:  ".",
			extraEntries: []map[string]string{
				{"path": "scripts", "mode": "040000", "type": "tree", "sha": treeSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.argv",
		},
		{
			name: "symlink script",
			argv: `["./scripts/link.sh"]`,
			cwd:  ".",
			extraEntries: []map[string]string{
				{"path": "scripts", "mode": "040000", "type": "tree", "sha": treeSHA},
				{"path": "scripts/real.sh", "mode": "100755", "type": "blob", "sha": fileBlobSHA},
				{"path": "scripts/link.sh", "mode": "120000", "type": "blob", "sha": linkFileBlobSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.argv",
		},
		{
			name: "symlink parent dir of script",
			argv: `["./linkdir/fallback.sh"]`,
			cwd:  ".",
			extraEntries: []map[string]string{
				{"path": "scripts", "mode": "040000", "type": "tree", "sha": treeSHA},
				{"path": "scripts/fallback.sh", "mode": "100755", "type": "blob", "sha": fileBlobSHA},
				{"path": "linkdir", "mode": "120000", "type": "blob", "sha": linkDirBlobSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.argv",
		},
		{
			name: "symlink cwd with PATH invocation",
			argv: `["go", "test"]`,
			cwd:  "linkdir",
			extraEntries: []map[string]string{
				{"path": "scripts", "mode": "040000", "type": "tree", "sha": treeSHA},
				{"path": "linkdir", "mode": "120000", "type": "blob", "sha": linkDirBlobSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.cwd",
		},
		{
			name: "symlink cwd with script invocation",
			argv: `["./fallback.sh"]`,
			cwd:  "linkdir",
			extraEntries: []map[string]string{
				{"path": "scripts", "mode": "040000", "type": "tree", "sha": treeSHA},
				{"path": "scripts/fallback.sh", "mode": "100755", "type": "blob", "sha": fileBlobSHA},
				{"path": "linkdir", "mode": "120000", "type": "blob", "sha": linkDirBlobSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.cwd",
		},
		{
			name: "file cwd with PATH invocation",
			argv: `["go", "test"]`,
			cwd:  "filecwd",
			extraEntries: []map[string]string{
				{"path": "filecwd", "mode": "100644", "type": "blob", "sha": fileBlobSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.cwd",
		},
		{
			name: "file cwd with script invocation",
			argv: `["./fallback.sh"]`,
			cwd:  "filecwd",
			extraEntries: []map[string]string{
				{"path": "filecwd", "mode": "100644", "type": "blob", "sha": fileBlobSHA},
			},
			wantState:    "malformed",
			wantDiagPath: "manifest.fallback.argv",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := baseV2 + fmt.Sprintf(`fallback:
  description: Runs the repository's unit tests for the changed packages.
  argv: %s
  cwd: %s
  timeout_seconds: 600
  prerequisites:
    - id: go
      kind: executable
      environment_binding: GO
`, tc.argv, tc.cwd)
			entries := []map[string]string{
				{"path": ".conveyor/kits/manifest.yaml", "mode": "100644", "type": "blob", "sha": manifestBlobSHA},
				{"path": ".conveyor/kits/fixture", "mode": "040000", "type": "tree", "sha": treeSHA},
				{"path": ".conveyor/kits/fixture/check.sh", "mode": "100755", "type": "blob", "sha": fileBlobSHA},
			}
			entries = append(entries, tc.extraEntries...)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app/installations/12":
					fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"},"suspended_at":null}`)
				case "/app/installations/12/access_tokens":
					json.NewEncoder(w).Encode(map[string]any{"token": "fixture-secret", "expires_at": time.Now().Add(time.Hour)})
				case "/installation/repositories":
					fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
				case "/repos/org/repo/git/commits/" + sha:
					json.NewEncoder(w).Encode(map[string]any{"sha": sha, "tree": map[string]string{"sha": treeSHA}})
				case "/repos/org/repo/git/trees/" + treeSHA:
					json.NewEncoder(w).Encode(map[string]any{"sha": treeSHA, "truncated": false, "tree": entries})
				case "/repos/org/repo/git/blobs/" + manifestBlobSHA:
					json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(manifest)), "size": len(manifest)})
				case "/repos/org/repo/git/blobs/" + linkFileBlobSHA:
					target := "real.sh"
					json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(target)), "size": len(target)})
				case "/repos/org/repo/git/blobs/" + linkDirBlobSHA:
					target := "scripts"
					json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(target)), "size": len(target)})
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()

			client := github.NewAppClient(server.Client(), server.URL)
			app := verificationAppFixture{core.WorkspaceGitHubAppCredential{PrivateKey: private}}
			app.credential.AppID = 41
			app.credential.InstallationID = 12
			app.credential.WorkspaceID = "demo"
			app.credential.Connected = true

			got := client.DiscoverVerification(store.WithWorkspace(t.Context(), "demo"), app, "demo", "org/repo", sha)
			if got.State != tc.wantState {
				t.Fatalf("state = %q, want %q (manifest=%+v)", got.State, tc.wantState, got.Manifest)
			}
			if got.Manifest == nil || got.Manifest.Fallback == nil {
				t.Fatalf("missing parsed manifest or fallback: %+v", got)
			}
			if len(got.Manifest.Kits) != 1 || len(got.Manifest.Kits[0].Diagnostics) != 0 {
				t.Fatalf("kit diagnostics affected by fallback: %+v", got.Manifest.Kits)
			}
			if tc.wantState == "present" {
				if len(got.Manifest.Fallback.Diagnostics) != 0 {
					t.Fatalf("unexpected fallback diagnostics: %+v", got.Manifest.Fallback.Diagnostics)
				}
				receipt := verification.Evaluate(got.Manifest, verification.SelectionContext{Stage: "verify", Pins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, ManifestRevision: sha}, got.Trees)
				if receipt.Invalid() || receipt.Fallback == nil || receipt.Fallback.State != verification.FallbackStandby || len(receipt.Fallback.Digest) != 64 {
					t.Fatalf("receipt = %+v", receipt)
				}
				if tc.wantDigest != "" && receipt.Fallback.Digest != tc.wantDigest {
					t.Fatalf("digest = %s, want %s", receipt.Fallback.Digest, tc.wantDigest)
				}
			} else {
				if len(got.Manifest.Fallback.Diagnostics) == 0 {
					t.Fatalf("expected fallback diagnostic, got none")
				}
				found := false
				for _, d := range got.Manifest.Fallback.Diagnostics {
					if d.Path == tc.wantDiagPath {
						found = true
					}
				}
				if !found {
					t.Fatalf("diagnostics = %+v, want path %q", got.Manifest.Fallback.Diagnostics, tc.wantDiagPath)
				}
			}
		})
	}
}
