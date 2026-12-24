package github_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/docsconfig"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// A discovery reads no recursive tree, and every outcome but present and absent
// names the read or check that failed. The reason never quotes the file.
func TestDiscoverDocumentationPolicy(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	sha, treeSHA, dirSHA, blobSHA := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	const (
		installation = "/app/installations/12"
		repositories = "/installation/repositories"
		marker       = "seeded_declaration_marker"
	)
	commitPath, rootPath := "/repos/org/repo/git/commits/"+sha, "/repos/org/repo/git/trees/"+treeSHA
	directoryPath, blobPath := "/repos/org/repo/git/trees/"+dirSHA, "/repos/org/repo/git/blobs/"+blobSHA
	// read is the request that decides the outcome. It is empty when the check
	// needs no request.
	for _, tc := range []struct{ mode, want, read, reason string }{
		{"present", "present", blobPath, ""},
		{"absent", "absent", rootPath, ""},
		{"malformed", "malformed", blobPath, "the documentation declaration could not be parsed"},
		{"unavailable", "unavailable", blobPath, "the declaration blob could not be read"},
		{"root-truncated-without-declaration", "unknown", rootPath, "the base commit's tree listing is truncated"},
		{"root-truncated-with-declaration", "present", blobPath, ""},
		{"permission", "unknown", repositories, "the workspace GitHub App cannot read the repository"},
		{"symlink", "malformed", directoryPath, "the declaration is not a regular file"},
		{"transient-root", "absent", rootPath, ""},
		{"transient-blob", "present", blobPath, ""},
		{"unavailable-root", "unknown", rootPath, "the base commit's tree could not be read"},
		{"bad-sha", "unknown", "", "the base revision is not a full commit SHA"},
		{"bad-slug", "unknown", "", "the repository slug is not owner/name"},
		{"token", "unknown", installation, "the workspace GitHub App token is unavailable"},
		{"unavailable-commit", "unknown", commitPath, "the base commit could not be read"},
		{"unavailable-directory", "unknown", directoryPath, "the .conveyor directory could not be read"},
		{"directory-truncated-without-declaration", "unknown", directoryPath, "the .conveyor directory listing is truncated"},
		{"bad-base64", "malformed", blobPath, "the declaration blob is not readable base64 content"},
		{"oversize", "malformed", blobPath, fmt.Sprintf("the declaration exceeds %d bytes", docsconfig.MaxFileBytes)},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			rootReads, blobReads := 0, 0
			hits := map[string]int{}
			content := "# " + marker + "\nschema_version: 1\ndocs:\n  - path: docs/api.md\n    governs: [internal/**]\nrule:\n  reason_required: true\n"
			switch tc.mode {
			case "malformed":
				content += marker + ": true\n"
				if _, err := docsconfig.Parse([]byte(content)); err == nil || !strings.Contains(err.Error(), marker) {
					t.Fatalf("the parser error does not quote the file, so the reason check proves nothing: %v", err)
				}
			case "oversize":
				content = strings.Repeat("#", docsconfig.MaxFileBytes+1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits[r.URL.Path]++
				switch r.URL.Path {
				case installation:
					if tc.mode == "token" {
						w.WriteHeader(403)
						return
					}
					fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"},"suspended_at":null}`)
				case "/app/installations/12/access_tokens":
					json.NewEncoder(w).Encode(map[string]any{"token": "fixture-secret", "expires_at": time.Now().Add(time.Hour)})
				case repositories:
					if tc.mode == "permission" {
						w.WriteHeader(403)
						return
					}
					fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
				case commitPath:
					if tc.mode == "unavailable-commit" {
						w.WriteHeader(404)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"sha": sha, "tree": map[string]string{"sha": treeSHA}})
				case rootPath:
					rootReads++
					if r.URL.Query().Get("recursive") != "" {
						t.Error("declaration discovery must not request a recursive repository tree")
					}
					if tc.mode == "unavailable-root" || tc.mode == "transient-root" && rootReads == 1 {
						w.WriteHeader(503)
						return
					}
					entries := []map[string]string{}
					if tc.mode != "absent" && tc.mode != "transient-root" && tc.mode != "root-truncated-without-declaration" {
						entries = append(entries, map[string]string{"path": ".conveyor", "mode": "040000", "type": "tree", "sha": dirSHA})
					}
					json.NewEncoder(w).Encode(map[string]any{"sha": treeSHA, "truncated": strings.HasPrefix(tc.mode, "root-truncated"), "tree": entries})
				case directoryPath:
					if r.URL.Query().Get("recursive") != "" {
						t.Error("declaration directory must not be recursive")
					}
					name, mode := "docs.yaml", "100644"
					switch tc.mode {
					case "unavailable-directory":
						w.WriteHeader(404)
						return
					case "directory-truncated-without-declaration":
						name = "other.yaml"
					case "symlink":
						mode = "120000"
					}
					json.NewEncoder(w).Encode(map[string]any{"sha": dirSHA, "truncated": strings.HasPrefix(tc.mode, "directory-truncated"), "tree": []map[string]string{{"path": name, "mode": mode, "type": "blob", "sha": blobSHA}}})
				case blobPath:
					blobReads++
					if tc.mode == "unavailable" || tc.mode == "transient-blob" && blobReads == 1 {
						w.WriteHeader(503)
						return
					}
					encoded := base64.StdEncoding.EncodeToString([]byte(content))
					if tc.mode == "bad-base64" {
						encoded = marker + "!"
					}
					json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": encoded, "size": len(content)})
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			app := verificationAppFixture{core.WorkspaceGitHubAppCredential{PrivateKey: private}}
			app.credential.AppID, app.credential.InstallationID = 41, 12
			app.credential.WorkspaceID, app.credential.Connected = "demo", true
			slug, revision := "org/repo", sha
			switch tc.mode {
			case "bad-sha":
				revision = "main"
			case "bad-slug":
				slug = "org"
			}
			got := github.NewAppClient(server.Client(), server.URL).DiscoverDocumentationPolicy(store.WithWorkspace(t.Context(), "demo"), app, "demo", slug, revision)
			if tc.read != "" && hits[tc.read] == 0 || tc.read == "" && len(hits) != 0 {
				t.Fatalf("the deciding read %q did not run: %v", tc.read, hits)
			}
			if got.State != tc.want || got.Revision != revision {
				t.Fatalf("discovery=%+v want=%s", got, tc.want)
			}
			if got.Reason != tc.reason || got.Limit != nil {
				t.Fatalf("reason=%q limit=%v want reason %q", got.Reason, got.Limit, tc.reason)
			}
			if tc.want == "present" && !strings.Contains(string(got.Bytes), marker) {
				t.Fatal("the marker was not in the file, so the reason check proves nothing")
			}
			if tc.want == "present" && (got.Policy == nil || len(got.Policy.Docs[0].Governs) != 1) {
				t.Fatalf("policy mapping lost: %+v", got)
			}
			if tc.mode == "transient-root" && rootReads != 2 || tc.mode == "transient-blob" && blobReads != 2 {
				t.Fatalf("transient read not retried: root=%d blob=%d", rootReads, blobReads)
			}
		})
	}
}

// Every read of a discovery and of a branch head reports a used-up GitHub
// request limit with its reset time and nothing else of the answer.
func TestDocsReadGuardRequestLimit(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	sha, treeSHA, dirSHA, blobSHA := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	reset := time.Date(2126, 12, 24, 10, 7, 36, 0, time.UTC)
	const sentinel = "github-response-sentinel"
	answers := map[string]string{
		"/app/installations/12":                `{"id":12,"app_id":41,"account":{"login":"org"},"suspended_at":null}`,
		"/app/installations/12/access_tokens":  fmt.Sprintf(`{"token":"fixture-secret","expires_at":%q}`, time.Now().Add(30*time.Minute).Format(time.RFC3339)),
		"/installation/repositories":           `{"repositories":[{"full_name":"org/repo"}]}`,
		"/repos/org/repo/git/ref/heads/main":   fmt.Sprintf(`{"object":{"sha":%q,"type":"commit"}}`, sha),
		"/repos/org/repo/git/commits/" + sha:   fmt.Sprintf(`{"sha":%q,"tree":{"sha":%q}}`, sha, treeSHA),
		"/repos/org/repo/git/trees/" + treeSHA: fmt.Sprintf(`{"sha":%q,"tree":[{"path":".conveyor","mode":"040000","type":"tree","sha":%q}]}`, treeSHA, dirSHA),
		"/repos/org/repo/git/trees/" + dirSHA:  fmt.Sprintf(`{"sha":%q,"tree":[{"path":"docs.yaml","mode":"100644","type":"blob","sha":%q}]}`, dirSHA, blobSHA),
		"/repos/org/repo/git/blobs/" + blobSHA: `{"encoding":"base64","content":"","size":0}`,
	}
	for _, tc := range []struct {
		path, state, reason string
		branch              bool
	}{
		{"/app/installations/12", "unknown", "the workspace GitHub App token is unavailable", false},
		{"/app/installations/12/access_tokens", "unknown", "the workspace GitHub App token is unavailable", false},
		{"/installation/repositories", "unknown", "the workspace GitHub App cannot read the repository", false},
		{"/repos/org/repo/git/commits/" + sha, "unknown", "the base commit could not be read", false},
		{"/repos/org/repo/git/trees/" + treeSHA, "unknown", "the base commit's tree could not be read", false},
		{"/repos/org/repo/git/trees/" + dirSHA, "unknown", "the .conveyor directory could not be read", false},
		{"/repos/org/repo/git/blobs/" + blobSHA, "unavailable", "the declaration blob could not be read", false},
		{"/app/installations/12", "rate_limited", "", true},
		{"/installation/repositories", "rate_limited", "", true},
		{"/repos/org/repo/git/ref/heads/main", "rate_limited", "", true},
	} {
		for _, timed := range []bool{true, false} {
			t.Run(fmt.Sprintf("branch=%t%s/timed=%t", tc.branch, tc.path, timed), func(t *testing.T) {
				limited := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != tc.path {
						answer, ok := answers[r.URL.Path]
						if !ok {
							t.Errorf("unexpected path %s", r.URL.Path)
						}
						fmt.Fprint(w, answer)
						return
					}
					limited++
					w.Header().Set("X-RateLimit-Remaining", "0")
					if timed {
						w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
					}
					w.WriteHeader(403)
					fmt.Fprintf(w, `{"message":%q}`, sentinel)
				}))
				defer server.Close()
				app := verificationAppFixture{core.WorkspaceGitHubAppCredential{PrivateKey: private}}
				app.credential.AppID, app.credential.InstallationID = 41, 12
				app.credential.WorkspaceID, app.credential.Connected = "demo", true
				ctx := store.WithWorkspace(t.Context(), "demo")
				client := github.NewAppClient(server.Client(), server.URL)
				var got github.DocumentationPolicyDiscovery
				if tc.branch {
					_, got.State, got.Limit = client.ResolveBranchHeadWithRetries(ctx, app, "demo", "org/repo", "main")
				} else {
					got = client.DiscoverDocumentationPolicy(ctx, app, "demo", "org/repo", sha)
				}
				want := &github.RequestLimit{}
				if timed {
					want.RetryAt = reset
				}
				if limited != 1 || got.State != tc.state || got.Reason != tc.reason || !reflect.DeepEqual(got.Limit, want) {
					t.Fatalf("limited reads=%d state=%s reason=%q limit=%+v, want one read, %s, %q and %+v", limited, got.State, got.Reason, got.Limit, tc.state, tc.reason, want)
				}
				if raw, err := json.Marshal(got); err != nil || strings.Contains(string(raw), "RetryAt") || strings.Contains(string(raw), sentinel) {
					t.Fatalf("encoded discovery=%s err=%v", raw, err)
				}
			})
		}
	}
}

func TestAgentAuthoredDocumentationBody(t *testing.T) {
	generated := github.SecretScopeTestLifecycleMarker + "\ndocs: none generated reason\n"
	if got := github.AgentAuthoredPullRequestBody(generated); strings.Contains(got, "docs: none") {
		t.Fatalf("generated statement accepted: %q", got)
	}
	if got := github.AgentAuthoredPullRequestBody("docs: none agent reason\r\n\r\n" + generated); !strings.Contains(got, "docs: none agent reason") || strings.Contains(got, "generated reason") {
		t.Fatalf("agent extraction=%q", got)
	}
}
