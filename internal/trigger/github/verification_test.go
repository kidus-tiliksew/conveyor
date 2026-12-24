package github_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/kitisolation"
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

	// One broken kit stays invalid by itself. The kits before and after it
	// keep the tree and the digest that they have in a clean manifest.
	clean := newIsolationForge(t, private, kitisolation.Clean(kitisolation.Script)).discover(t)
	if clean.State != "present" {
		t.Fatalf("clean control: %s %+v", clean.State, isolationReceipt(clean))
	}
	checkIsolationSiblings(t, clean, clean)
	for _, shape := range kitisolation.Shapes() {
		t.Run(shape.Name, func(t *testing.T) {
			got := newIsolationForge(t, private, shape.Commit(kitisolation.Script)).discover(t)
			want := "malformed"
			if shape.DigestOnly {
				want = "present"
			}
			if got.State != want {
				t.Fatalf("state %q want %s", got.State, want)
			}
			checkIsolationSiblings(t, got, clean)
			receipt := isolationReceipt(got)
			if len(receipt.Diagnostics) != 0 || len(receipt.Kits) != 3 || receipt.Kits[1].KitID != kitisolation.Broken || receipt.Kits[1].Eligibility != "invalid" || receipt.Kits[1].Digest != "" {
				t.Fatalf("broken kit = %+v", receipt)
			}
			if !isolationCause(receipt.Kits[1].Reasons, shape.Field, shape.Cause) {
				t.Fatalf("missing manifest entry cause %s %q: %+v", shape.Field, shape.Cause, receipt.Kits[1].Reasons)
			}
		})
	}

	for _, shape := range kitisolation.ValidShapes() {
		t.Run("valid/"+shape.Name, func(t *testing.T) {
			got := newIsolationForge(t, private, shape.Commit(kitisolation.Script)).discover(t)
			kit := isolationReceipt(got).Kits[1]
			if got.State != "present" || kit.Eligibility != "eligible" || len(kit.Digest) != 64 {
				t.Fatalf("valid kit refused: %s %+v", got.State, kit)
			}
			checkIsolationSiblings(t, got, clean)
		})
	}
	for _, shape := range kitisolation.RefusedOutputs() {
		t.Run("refused/"+shape.Name, func(t *testing.T) {
			got := newIsolationForge(t, private, shape.Commit(kitisolation.Script)).discover(t)
			kit := isolationReceipt(got).Kits[1]
			if got.State != "malformed" || kit.Eligibility != "invalid" || !isolationCause(kit.Reasons, shape.Field, shape.Cause) {
				t.Fatalf("output accepted: %s, want %s %q in %+v", got.State, shape.Field, shape.Cause, kit)
			}
			checkIsolationSiblings(t, got, clean)
		})
	}

	t.Run("nested", func(t *testing.T) {
		// The folder of the second kit holds the folder of the third.
		inner := "kits/" + kitisolation.GoodB + "/inner"
		for _, tc := range []struct {
			name         string
			extra        []kitisolation.File
			outer, inner string
		}{
			{"clean", nil, "", ""},
			{"link leaves the inner folder only", []kitisolation.File{{Path: inner + "/link", Mode: "120000", Body: "../check.sh"}}, "", `/inner/link": path escapes the kit folder`},
			{"gitlink lies in both folders", []kitisolation.File{{Path: inner + "/vendor", Mode: "160000"}}, `/inner/vendor": gitlink`, `/inner/vendor": gitlink`},
			{"link leaves both folders", []kitisolation.File{{Path: inner + "/link", Mode: "120000", Body: "../../outside.sh"}}, `/inner/link": path escapes the kit folder`, `/inner/link": path escapes the kit folder`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				extra := append([]kitisolation.File{{Path: inner + "/check.sh", Mode: "100755", Body: kitisolation.Script}}, tc.extra...)
				manifest := kitisolation.Manifest(kitisolation.Kit(kitisolation.GoodA, "kits/"+kitisolation.GoodA), kitisolation.Kit(kitisolation.GoodB, "kits/"+kitisolation.GoodB), kitisolation.Kit(kitisolation.Broken, inner))
				files := kitisolation.Files(manifest, kitisolation.Script, extra...)
				got := newIsolationForge(t, private, files).discover(t)
				receipt := isolationReceipt(got)
				if len(receipt.Kits) != 3 || receipt.Kits[0].Eligibility != "eligible" || receipt.Kits[0].Digest != kitisolation.Digests[kitisolation.GoodA] {
					t.Fatalf("separate kit = %+v", receipt)
				}
				for i, cause := range map[int]string{1: tc.outer, 2: tc.inner} {
					kit := receipt.Kits[i]
					if cause == "" {
						// The outer digest covers every file of the inner folder.
						tree := []verification.TreeEntry{}
						for _, f := range files {
							if rest, ok := strings.CutPrefix(f.Path, got.Manifest.Kits[i].Path+"/"); ok {
								tree = append(tree, verification.TreeEntry{Mode: f.Mode, Path: rest, BlobOID: f.OID()})
							}
						}
						want, err := verification.ContentDigest(got.Manifest.Kits[i], tree)
						if err != nil || kit.Eligibility != "eligible" || kit.Digest != want {
							t.Fatalf("kit %s digest differs from its whole folder: %+v, want %s %v", kit.KitID, kit, want, err)
						}
						continue
					}
					if kit.Eligibility != "invalid" || !isolationCause(kit.Reasons, fmt.Sprintf("manifest.kits[%d].path", i), cause) {
						t.Fatalf("kit %s lacks cause %q: %+v", kit.KitID, cause, kit)
					}
				}
			})
		}
	})

	t.Run("bounds", func(t *testing.T) {
		folder := "kits/" + kitisolation.Broken
		chain := func(links int) []kitisolation.File {
			files := []kitisolation.File{{Path: folder + "/check.sh", Mode: "100755", Body: kitisolation.Script}}
			for i := range links {
				target := fmt.Sprintf("n%02d", i+1)
				if i == links-1 {
					target = "check.sh"
				}
				files = append(files, kitisolation.File{Path: fmt.Sprintf("%s/n%02d", folder, i), Mode: "120000", Body: target})
			}
			return files
		}
		many := []kitisolation.File{{Path: folder + "/check.sh", Mode: "100755", Body: kitisolation.Script}}
		for i := range 25 {
			many = append(many, kitisolation.File{Path: fmt.Sprintf("%s/m%02d", folder, i), Mode: "160000"})
		}
		kit := kitisolation.Kit(kitisolation.Broken, folder)
		// A declared write destination may be new, so its absence is no fault.
		writes := strings.Replace(kit, "        required_assertions:", "        permissions: [{kind: filesystem_write, path: out/new.txt}]\n        required_assertions:", 1)
		for _, tc := range []struct {
			name  string
			files []kitisolation.File
			cause string
			kit   string
		}{
			{"new write destination", chain(0), "", writes},
			{"39 links", chain(39), "", kit},
			{"40 links", chain(40), `"kits/broken/n00": symlink cycle`, kit},
			{"4096 bytes", append(chain(0), kitisolation.File{Path: folder + "/link", Mode: "120000", Body: kitisolation.Target4096}), "", kit},
			{"empty target", append(chain(0), kitisolation.File{Path: folder + "/link", Mode: "120000"}), "symlink has an empty target", kit},
			{"many faults", many, "5 further unsafe entries omitted", kit},
		} {
			t.Run(tc.name, func(t *testing.T) {
				shape := kitisolation.Shape{Kit: tc.kit, Files: tc.files}
				got := newIsolationForge(t, private, shape.Commit(kitisolation.Script)).discover(t)
				checkIsolationSiblings(t, got, clean)
				kit := isolationReceipt(got).Kits[1]
				if tc.cause == "" {
					if got.State != "present" || kit.Eligibility != "eligible" {
						t.Fatalf("valid kit refused: %s %+v", got.State, kit)
					}
				} else if got.State != "malformed" || kit.Eligibility != "invalid" || !isolationCause(kit.Reasons, "manifest.kits[1].path", tc.cause) {
					t.Fatalf("missing cause %q: %s %+v", tc.cause, got.State, kit)
				}
			})
		}
	})

	// A failed symlink read is GitHub's answer, not a fault of a kit. It ends
	// discovery for the repository, before or after a real fault.
	readFailures := map[string]struct {
		state string
		reply func(w http.ResponseWriter, body string)
	}{
		"missing blob":     {"unavailable", func(w http.ResponseWriter, _ string) { w.WriteHeader(404) }},
		"bad JSON":         {"unavailable", func(w http.ResponseWriter, _ string) { fmt.Fprint(w, "{") }},
		"permission":       {"permission", func(w http.ResponseWriter, _ string) { w.WriteHeader(403) }},
		"transport":        {"transport", func(w http.ResponseWriter, _ string) { w.WriteHeader(503) }},
		"no size":          {"truncated", func(w http.ResponseWriter, _ string) { fmt.Fprint(w, `{"encoding":"base64","content":""}`) }},
		"no content":       {"truncated", func(w http.ResponseWriter, _ string) { fmt.Fprint(w, `{"encoding":"base64","size":0}`) }},
		"unknown encoding": {"truncated", func(w http.ResponseWriter, _ string) { fmt.Fprint(w, `{"encoding":"none","content":"","size":0}`) }},
		"bad base64":       {"truncated", func(w http.ResponseWriter, _ string) { fmt.Fprint(w, `{"encoding":"base64","content":"!","size":1}`) }},
		"cut content": {"truncated", func(w http.ResponseWriter, body string) {
			json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(body[:1])), "size": len(body)})
		}},
	}
	broken := "kits/" + kitisolation.Broken
	named := strings.Replace(kitisolation.Kit(kitisolation.Broken, broken), "./check.sh", "./link", 1)
	unnamed := kitisolation.Kit(kitisolation.Broken, broken)
	faulty := kitisolation.Kit("faulty", "kits/faulty")
	badField := strings.Replace(faulty, "kind: script", "kind: robot", 1)
	link := kitisolation.File{Path: broken + "/link", Mode: "120000", Body: "check.sh"}
	readFiles := func(kits ...string) []kitisolation.File {
		return kitisolation.Files(kitisolation.Manifest(kits...), kitisolation.Script, link,
			kitisolation.File{Path: broken + "/check.sh", Mode: "100755", Body: kitisolation.Script},
			kitisolation.File{Path: "kits/faulty/check.sh", Mode: "100755", Body: kitisolation.Script},
			kitisolation.File{Path: "kits/faulty/vendor", Mode: "160000"})
	}
	t.Run("read", func(t *testing.T) {
		for order, kits := range map[string][]string{
			"unnamed link before a gitlink":  {unnamed, faulty},
			"unnamed link after a gitlink":   {faulty, unnamed},
			"named link before a bad field":  {named, badField},
			"named link after a bad field":   {badField, named},
			"unnamed link after a bad field": {badField, unnamed},
		} {
			t.Run(order, func(t *testing.T) {
				// The same reader reaches the link and reports the real fault.
				control := newIsolationForge(t, private, readFiles(kits...))
				if got := control.discover(t); got.State != "malformed" || got.Manifest == nil || control.reads(link) != 1 {
					t.Fatalf("control: %s after %d link reads", got.State, control.reads(link))
				}
				for name, failure := range readFailures {
					t.Run(name, func(t *testing.T) {
						forge := newIsolationForge(t, private, readFiles(kits...))
						forge.fail[link.OID()] = func(w http.ResponseWriter) { failure.reply(w, link.Body) }
						got := forge.discover(t)
						if got.State != failure.state || got.Manifest != nil || got.Trees != nil {
							t.Fatalf("a failed read became a kit fault: state %q want %q, manifest %+v", got.State, failure.state, got.Manifest)
						}
						if forge.reads(link) != 1 {
							t.Fatalf("link read %d times", forge.reads(link))
						}
					})
				}
			})
		}
	})
	t.Run("quota", func(t *testing.T) {
		second := kitisolation.File{Path: broken + "/second", Mode: "120000", Body: "./check.sh"}
		for name, kit := range map[string]string{
			"named":   strings.Replace(named, "    exercises:", "    ui: {argv: [\"./second\"], port: 8080, assets: []}\n    exercises:", 1),
			"unnamed": unnamed,
		} {
			t.Run(name, func(t *testing.T) {
				files := append(readFiles(kit), second)
				control := newIsolationForge(t, private, files)
				if got := control.discover(t); got.State != "present" || control.reads(link) != 1 || control.reads(second) != 1 {
					t.Fatalf("control: %s after %d and %d reads", got.State, control.reads(link), control.reads(second))
				}
				for state, reply := range map[string]func(http.ResponseWriter){
					"rate_limited": func(w http.ResponseWriter) {
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.WriteHeader(403)
					},
					"transport": func(w http.ResponseWriter) { w.WriteHeader(503) },
				} {
					forge := newIsolationForge(t, private, files)
					// The first failure names the state, and no request follows it.
					forge.fail[link.OID()] = reply
					forge.fail[second.OID()] = reply
					got := forge.discover(t)
					if got.State != state || got.Manifest != nil {
						t.Fatalf("state %q want %q", got.State, state)
					}
					if n := forge.reads(link) + forge.reads(second); n != 1 {
						t.Fatalf("%s: %d blobs requested after a failed read, want 1", state, n)
					}
				}
			})
		}
	})
}

// isolationForge serves one commit of a repository and counts its blob reads.
type isolationForge struct {
	private string
	files   []kitisolation.File
	fail    map[string]func(http.ResponseWriter)
	mu      sync.Mutex
	blobs   map[string]int
}

func newIsolationForge(t *testing.T, private string, files []kitisolation.File) *isolationForge {
	t.Helper()
	return &isolationForge{private: private, files: files, fail: map[string]func(http.ResponseWriter){}, blobs: map[string]int{}}
}

func (f *isolationForge) reads(file kitisolation.File) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.blobs[file.OID()]
}

func (f *isolationForge) discover(t *testing.T) github.VerificationDiscovery {
	t.Helper()
	sha, treeSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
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
			json.NewEncoder(w).Encode(map[string]any{"sha": treeSHA, "truncated": false, "tree": kitisolation.Listing(f.files)})
		default:
			oid, _ := strings.CutPrefix(r.URL.Path, "/repos/org/repo/git/blobs/")
			f.mu.Lock()
			f.blobs[oid]++
			f.mu.Unlock()
			if reply := f.fail[oid]; reply != nil {
				reply(w)
				return
			}
			for _, file := range f.files {
				if file.Mode != "160000" && file.OID() == oid {
					json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(file.Body)), "size": len(file.Body)})
					return
				}
			}
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	app := verificationAppFixture{core.WorkspaceGitHubAppCredential{PrivateKey: f.private}}
	app.credential.AppID = 41
	app.credential.InstallationID = 12
	app.credential.WorkspaceID = "demo"
	app.credential.Connected = true
	return github.NewAppClient(server.Client(), server.URL).DiscoverVerification(store.WithWorkspace(t.Context(), "demo"), app, "demo", "org/repo", sha)
}

func isolationReceipt(d github.VerificationDiscovery) verification.SelectionReceipt {
	return verification.Evaluate(d.Manifest, verification.SelectionContext{Stage: "verify", Pins: []verification.Pin{{Kind: "requirement", DocumentID: kitisolation.Requirement, Version: 1}}, ManifestRevision: d.Revision}, d.Trees)
}

func isolationCause(reasons []verification.SelectionReason, field, cause string) bool {
	return slices.ContainsFunc(reasons, func(r verification.SelectionReason) bool {
		return r.Code == "invalid_entry" && r.Path == field && strings.Contains(r.Message, cause)
	})
}

// checkIsolationSiblings requires both valid kits to be eligible with their
// pinned digests and the trees of the clean manifest.
func checkIsolationSiblings(t *testing.T, got, clean github.VerificationDiscovery) {
	t.Helper()
	if got.Manifest == nil {
		t.Fatalf("no manifest in state %q", got.State)
	}
	sorted := func(entries []verification.TreeEntry) []verification.TreeEntry {
		entries = slices.Clone(entries)
		slices.SortFunc(entries, func(a, b verification.TreeEntry) int { return strings.Compare(a.Path, b.Path) })
		return entries
	}
	kits := map[string]verification.KitReceipt{}
	for _, kit := range isolationReceipt(got).Kits {
		kits[kit.KitID] = kit
	}
	for id, digest := range kitisolation.Digests {
		if kit := kits[id]; kit.Eligibility != "eligible" || kit.Digest != digest {
			t.Fatalf("valid kit %s = %+v, want digest %s", id, kit, digest)
		}
		if tree := sorted(got.Trees[id]); len(tree) == 0 || !slices.Equal(tree, sorted(clean.Trees[id])) {
			t.Fatalf("tree of %s = %+v, want %+v", id, tree, clean.Trees[id])
		}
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
