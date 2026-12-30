package github_test

import (
	"context"
	"crypto/sha256"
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
				case "/app/installations/12/access_tokens":
					if mode == "token_transport" {
						w.WriteHeader(503)
						return
					}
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
					entries := []map[string]string{{"path": "docs/README.md", "mode": "100644", "type": "blob", "sha": blobSHA}}
					if mode != "no_manifest" {
						entries = append(entries, map[string]string{"path": ".conveyor/kits/manifest.yaml", "mode": "100644", "type": "blob", "sha": blobSHA}, map[string]string{"path": ".conveyor/kits/fixture", "mode": "040000", "type": "tree", "sha": treeSHA}, map[string]string{"path": ".conveyor/kits/fixture/check.sh", "mode": "100755", "type": "blob", "sha": sha})
					}
					if mode == "invalid_tree" {
						entries[1]["path"] = "../manifest.yaml"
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
			// A reader can find a file that no kit declares, also without a manifest.
			if (mode == "present" || mode == "no_manifest") && got.Entries["docs/README.md"].BlobOID != blobSHA {
				t.Fatalf("tree entries %v", got.Entries)
			}
			if raw, err := json.Marshal(got); err != nil || strings.Contains(string(raw), "README") {
				t.Fatalf("the whole tree leaves the process: %s, %v", raw, err)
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

// TestVerificationDiscoveryNamedLinks declares an unsafe link as the entrypoint
// of an exercise. The walk over the kit folder refuses the same links by
// itself, so each case requires the reason of the exercise, which only the
// check of the declared path can give.
func TestVerificationDiscoveryNamedLinks(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	clean := newIsolationForge(t, private, kitisolation.Clean(kitisolation.Script)).discover(t)
	checkIsolationSiblings(t, clean, clean)
	const field = "manifest.kits[1].exercises[0].argv"
	folder := "kits/" + kitisolation.Broken
	check := kitisolation.File{Path: folder + "/check.sh", Mode: "100755", Body: kitisolation.Script}
	link := func(target string, extra ...kitisolation.File) []kitisolation.File {
		return append([]kitisolation.File{{Path: folder + "/link", Mode: "120000", Body: target}, check}, extra...)
	}
	vendor := func(mode string) kitisolation.File {
		file := kitisolation.File{Path: folder + "/vendor", Mode: mode}
		if mode != "160000" {
			file.Body = kitisolation.Script
		}
		return file
	}
	chain := func(links int) []kitisolation.File {
		var files []kitisolation.File
		for i := range links {
			target := fmt.Sprintf("n%02d", i+1)
			if i == links-1 {
				target = "check.sh"
			}
			files = append(files, kitisolation.File{Path: fmt.Sprintf("%s/n%02d", folder, i), Mode: "120000", Body: target})
		}
		return append(files, check)
	}
	type commit struct {
		name  string
		files []kitisolation.File
	}
	// The first file of each commit is the link that the manifest names.
	for _, tc := range []struct {
		name, entry string
		safe        commit
		refused     []commit
		cause       string
	}{
		{"absolute", "./link", commit{"link inside the kit", link("./check.sh")}, []commit{{"absolute target", link("/check.sh")}}, "symlink has an absolute target"},
		{"escape", "./link", commit{"link inside the kit", link("./check.sh")}, []commit{{"target beside the kit", link("../outside.sh")}}, "path escapes the kit folder"},
		{"size", "./link", commit{"4096 bytes", link(kitisolation.Target4096)}, []commit{{"4097 bytes", link(kitisolation.Target4097)}}, "symlink target exceeds 4096 bytes"},
		{"chain", "./n00", commit{"39 links", chain(39)}, []commit{{"40 links", chain(40)}, {"41 links", chain(41)}}, "symlink cycle, or a chain of 40 or more links"},
		{"gitlink", "./link", commit{"regular file", link("vendor", vendor("100755"))}, []commit{{"gitlink", link("vendor", vendor("160000"))}}, "path leads into a gitlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discover := func(t *testing.T, c commit) (github.VerificationDiscovery, verification.KitReceipt) {
				t.Helper()
				shape := kitisolation.Shape{Kit: strings.Replace(kitisolation.Kit(kitisolation.Broken, folder), "./check.sh", tc.entry, 1), Files: c.files}
				forge := newIsolationForge(t, private, shape.Commit(kitisolation.Script))
				got := forge.discover(t)
				if got.Manifest == nil {
					t.Fatalf("no parsed manifest in state %q", got.State)
				}
				named := c.files[0]
				if n := forge.reads(named); n != 1 {
					t.Fatalf("the named link was read %d times, want 1", n)
				}
				if got.MetadataHashes[named.Path] != fmt.Sprintf("%x", sha256.Sum256([]byte(named.Body))) {
					t.Fatalf("the hash of the named link is not the hash of its committed target")
				}
				receipt := isolationReceipt(got)
				if len(receipt.Diagnostics) != 0 || len(receipt.Kits) != 3 || receipt.Kits[1].KitID != kitisolation.Broken {
					t.Fatalf("receipt does not hold the three kits: %+v", receipt)
				}
				checkIsolationSiblings(t, got, clean)
				return got, receipt.Kits[1]
			}
			t.Run("safe/"+tc.safe.name, func(t *testing.T) {
				got, kit := discover(t, tc.safe)
				if got.State != "present" || kit.Eligibility != "eligible" || len(kit.Digest) != 64 {
					t.Fatalf("safe link refused: %s %+v", got.State, kit)
				}
			})
			for _, c := range tc.refused {
				t.Run("refused/"+c.name, func(t *testing.T) {
					got, kit := discover(t, c)
					if got.State != "malformed" || kit.Eligibility != "invalid" || kit.Digest != "" {
						t.Fatalf("unsafe link accepted: %s %+v", got.State, kit)
					}
					if !slices.Contains(kit.Reasons, verification.SelectionReason{Code: "invalid_entry", Path: field, Message: tc.cause}) {
						t.Fatalf("missing exercise cause %s %q: %+v", field, tc.cause, kit.Reasons)
					}
				})
			}
		})
	}
}

// TestVerificationDiscoveryPrivateResult sends the installation token once and
// a marker in a field that discovery does not use in every answer. The result
// is stored and shown to people, so it may hold neither. No failure message
// prints the result, the token or a request header.
func TestVerificationDiscoveryPrivateResult(t *testing.T) {
	_, private := github.SecretScopeTestKey(t)
	const token, marker = "fixture-secret", "unrelated-forge-reply"
	secrets := []struct{ name, value string }{{"installation token", token}, {"unrelated reply", marker}}
	// The manifest bytes are base64 in the JSON, so a leak inside them shows
	// only after decoding.
	leaks := func(t *testing.T, d github.VerificationDiscovery) []string {
		t.Helper()
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal("the result does not marshal")
		}
		var sent struct {
			ManifestBytes string `json:"manifest_bytes"`
		}
		if json.Unmarshal(raw, &sent) != nil {
			t.Fatal("the marshalled result does not parse")
		}
		manifest, err := base64.StdEncoding.DecodeString(sent.ManifestBytes)
		if err != nil {
			t.Fatal("the marshalled manifest bytes are not base64")
		}
		var found []string
		for _, secret := range secrets {
			if strings.Contains(string(raw), secret.value) {
				found = append(found, "JSON holds the "+secret.name)
			}
			if strings.Contains(string(manifest), secret.value) {
				found = append(found, "decoded manifest_bytes hold the "+secret.name)
			}
		}
		return found
	}

	folder := "kits/" + kitisolation.Broken
	kit := strings.Replace(kitisolation.Kit(kitisolation.Broken, folder), "./check.sh", "./link", 1)
	commit := func(target string) (kitisolation.File, []kitisolation.File) {
		link := kitisolation.File{Path: folder + "/link", Mode: "120000", Body: target}
		return link, kitisolation.Shape{Kit: kit, Files: []kitisolation.File{link, {Path: folder + "/check.sh", Mode: "100755", Body: kitisolation.Script}}}.Commit(kitisolation.Script)
	}
	safe, safeFiles := commit("./check.sh")
	absolute, absoluteFiles := commit("/check.sh")
	const repo = "/repos/org/repo/git/"
	mint, commitPath, treePath := "/app/installations/12/access_tokens", repo+"commits/"+strings.Repeat("a", 40), repo+"trees/"+strings.Repeat("b", 40)
	blob := func(file kitisolation.File) string { return repo + "blobs/" + file.OID() }
	start := []string{"POST " + mint + " 200", "GET /installation/repositories 200"}
	// The parser reads the named link first. The folder walk then reads the two
	// links of the first valid kit.
	complete := func(files []kitisolation.File, link kitisolation.File) []string {
		trace := append(slices.Clone(start), "GET "+commitPath+" 200", "GET "+treePath+" 200")
		byPath := map[string]kitisolation.File{}
		for _, file := range files {
			byPath[file.Path] = file
		}
		for _, p := range []string{".conveyor/kits/manifest.yaml", link.Path, "kits/" + kitisolation.GoodA + "/latest", "kits/" + kitisolation.GoodA + "/sub/up"} {
			trace = append(trace, "GET "+blob(byPath[p])+" 200")
		}
		return trace
	}

	for _, tc := range []struct {
		name, state string
		files       []kitisolation.File
		link        kitisolation.File
		// missing is the path that the forge answers with 404.
		missing string
		trace   []string
	}{
		{"present", "present", safeFiles, safe, "", complete(safeFiles, safe)},
		{"absolute named link", "malformed", absoluteFiles, absolute, "", complete(absoluteFiles, absolute)},
		{"link 404", "unavailable", safeFiles, safe, blob(safe), append(complete(safeFiles, safe)[:5], "GET "+blob(safe)+" 404")},
		{"commit 404", "unknown_revision", safeFiles, safe, commitPath, append(slices.Clone(start), "GET "+commitPath+" 404")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type exchange struct{ path, call, authorization, body string }
			var seen []exchange
			missing := tc.missing
			forge := newIsolationForge(t, private, tc.files)
			forge.wrap = func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					answer := httptest.NewRecorder()
					if r.URL.Path == missing {
						answer.WriteHeader(http.StatusNotFound)
						fmt.Fprint(answer, `{"message":"Not Found"}`)
					} else {
						next.ServeHTTP(answer, r)
					}
					fields := map[string]any{}
					if json.Unmarshal(answer.Body.Bytes(), &fields) != nil {
						t.Errorf("the answer of %s is no JSON object", r.URL.Path)
					}
					fields["unused_by_discovery"] = marker
					body, err := json.Marshal(fields)
					if err != nil {
						t.Errorf("the answer of %s does not marshal", r.URL.Path)
					}
					w.WriteHeader(answer.Code)
					n, err := w.Write(body)
					if err != nil {
						t.Errorf("the answer of %s was not sent", r.URL.Path)
					}
					forge.mu.Lock()
					defer forge.mu.Unlock()
					seen = append(seen, exchange{r.URL.Path, fmt.Sprintf("%s %s %d", r.Method, r.URL.Path, answer.Code), r.Header.Get("Authorization"), string(body[:n])})
				})
			}
			// verify runs one discovery on this forge and returns the number of
			// tree reads that the run made.
			verify := func(t *testing.T, state string, want []string) (github.VerificationDiscovery, int) {
				t.Helper()
				forge.mu.Lock()
				seen = nil
				forge.mu.Unlock()
				got := forge.discover(t)
				// The search comes before every other check, so a leak fails
				// with its own message.
				if found := leaks(t, got); len(found) != 0 {
					t.Fatalf("%s: %s", tc.name, strings.Join(found, "; "))
				}
				// A search that finds nothing proves nothing until it finds a
				// planted copy in the same result.
				for _, secret := range secrets {
					inText, inManifest := got, got
					inText.Revision += secret.value
					inManifest.ManifestBytes = append(slices.Clone(got.ManifestBytes), secret.value...)
					if !slices.Equal(leaks(t, inText), []string{"JSON holds the " + secret.name}) {
						t.Fatalf("%s: the search of the JSON misses a planted %s", tc.name, secret.name)
					}
					if !slices.Equal(leaks(t, inManifest), []string{"decoded manifest_bytes hold the " + secret.name}) {
						t.Fatalf("%s: the search of the manifest bytes misses a planted %s", tc.name, secret.name)
					}
				}
				forge.mu.Lock()
				defer forge.mu.Unlock()
				var trace []string
				trees := 0
				for _, e := range seen {
					trace = append(trace, e.call)
					if e.path == treePath {
						trees++
					}
					if !strings.Contains(e.body, marker) {
						t.Fatalf("%s: the forge sent no marker in %s", tc.name, e.call)
					}
					if strings.Contains(e.body, token) != (e.path == mint) {
						t.Fatalf("%s: only the token answer may carry the token, and %s breaks that", tc.name, e.call)
					}
					if (e.authorization == "Bearer "+token) != (e.path != mint) {
						t.Fatalf("%s: every read, and not the token request, must use the token, and %s breaks that", tc.name, e.call)
					}
				}
				if !slices.Equal(trace, want) {
					t.Fatalf("%s: requests\n%s\nwant\n%s", tc.name, strings.Join(trace, "\n"), strings.Join(want, "\n"))
				}
				if got.State != state {
					t.Fatalf("%s: state %q want %q", tc.name, got.State, state)
				}
				if got.Revision != strings.Repeat("a", 40) {
					t.Fatalf("%s: the result names another revision", tc.name)
				}
				return got, trees
			}
			got, trees := verify(t, tc.state, tc.trace)

			if tc.name == "commit 404" {
				if trees != 0 || got.ManifestBytes != nil || got.ManifestHash != "" || got.Manifest != nil || got.Trees != nil {
					t.Fatalf("%s: discovery went on after the missing commit, with %d tree reads", tc.name, trees)
				}
				// The same recorder sees the tree read once the commit exists.
				missing = ""
				if _, trees := verify(t, "present", complete(tc.files, tc.link)); trees != 1 {
					t.Fatalf("%s: %d tree reads after the commit exists, want 1", tc.name, trees)
				}
				return
			}
			manifest := tc.files[slices.IndexFunc(tc.files, func(f kitisolation.File) bool { return f.Path == ".conveyor/kits/manifest.yaml" })].Body
			if string(got.ManifestBytes) != manifest || got.ManifestHash != fmt.Sprintf("%x", sha256.Sum256([]byte(manifest))) {
				t.Fatalf("%s: the manifest bytes or their hash differ from the commit", tc.name)
			}
			if tc.name == "link 404" {
				if got.Manifest != nil || got.Trees != nil {
					t.Fatalf("%s: a failed read left a parsed manifest or trees", tc.name)
				}
				return
			}
			if got.Manifest == nil || len(got.Manifest.Kits) != 3 || len(got.Trees) != 3 {
				t.Fatalf("%s: the result does not hold the three kits", tc.name)
			}
			for _, k := range got.Manifest.Kits {
				var want []verification.TreeEntry
				for _, f := range tc.files {
					if rest, ok := strings.CutPrefix(f.Path, k.Path+"/"); ok {
						want = append(want, verification.TreeEntry{Path: rest, Mode: f.Mode, BlobOID: f.OID()})
					}
				}
				entries := slices.Clone(got.Trees[k.ID])
				slices.SortFunc(entries, func(a, b verification.TreeEntry) int { return strings.Compare(a.Path, b.Path) })
				if len(want) == 0 || !slices.Equal(entries, want) {
					t.Fatalf("%s: the paths, modes or blob IDs of kit %s differ from the commit", tc.name, k.ID)
				}
			}
			reasons := isolationReceipt(got).Kits[1].Reasons
			refused := slices.Contains(reasons, verification.SelectionReason{Code: "invalid_entry", Path: "manifest.kits[1].exercises[0].argv", Message: "symlink has an absolute target"})
			if refused != (tc.name == "absolute named link") {
				t.Fatalf("%s: exercise refused = %t", tc.name, refused)
			}
		})
	}
}

// isolationForge serves one commit of a repository and counts its blob reads.
type isolationForge struct {
	private string
	files   []kitisolation.File
	fail    map[string]func(http.ResponseWriter)
	// wrap, when set, stands between the forge and the network, so a test can
	// change and record the answers that are really sent.
	wrap  func(http.Handler) http.Handler
	mu    sync.Mutex
	blobs map[string]int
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
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	})
	if f.wrap != nil {
		handler = f.wrap(handler)
	}
	server := httptest.NewServer(handler)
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
