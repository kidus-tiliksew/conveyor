package main

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// Fixture items for a draft that passes every check (req-local-planning
// REQ-1). Tests copy the fixture into t.TempDir and mutate one item.
const (
	planFixtureRequirement = "---\nmode: create\n---\n# Demo capability\n\nThe demo capability keeps drafts local.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: The CLI shall check drafts.\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: When a draft is checked, the CLI shall print failures.\n```\n"
	planFixtureDecision    = "statement: Check drafts in the CLI, as req-demo REQ-1 requires.\ncontext: req-demo AC-1.1 needs an offline check.\nalternatives_rejected: A server-side check was rejected.\n"
	planFixtureDesign      = "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\nKeeps drafts local.\n\nLinks: req-demo REQ-1, draft:dec/use-cli.\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
	planFixtureBuildTask   = "---\nrepo: conveyor\nrequirement_ids: [req-demo]\nsystem_design_ids: [feature-demo]\n---\nImplement req-demo AC-1.1 as feature-demo describes, following draft:dec/use-cli.\n"
	planFixtureDocsTask    = "---\nrepo: conveyor\ndepends_on: [draft:task/build]\n---\nDocument the check after draft:task/build.\n"
)

func writePlanFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// isolatePlanGit keeps git from discovering a repository above dir, so a
// temporary directory is outside every working tree wherever tests run.
func isolatePlanGit(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("GIT_CEILING_DIRECTORIES", dir)
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
}

// newPlanFixture writes the passing draft outside any git working tree.
func newPlanFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	isolatePlanGit(t, base)
	root := filepath.Join(base, "draft")
	writePlanFixture(t, root)
	return root
}

func writePlanFixture(t *testing.T, root string) {
	t.Helper()
	writePlanFile(t, root, "requirements/req-demo.md", planFixtureRequirement)
	writePlanFile(t, root, "decisions/use-cli.yaml", planFixtureDecision)
	writePlanFile(t, root, "system-designs/feature-demo.md", planFixtureDesign)
	writePlanFile(t, root, "tasks/build.md", planFixtureBuildTask)
	writePlanFile(t, root, "tasks/docs.md", planFixtureDocsTask)
	writePlanFile(t, root, "notes/review.md", "Reviewer notes are never pushed.\n")
}

func planGitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v %s", strings.Join(args, " "), err, out)
	}
}

// newPlanRepo creates a git repository named "repo" with one tracked file
// and returns the repository and a draft directory inside it.
func newPlanRepo(t *testing.T, ignore bool) (string, string) {
	t.Helper()
	base := t.TempDir()
	isolatePlanGit(t, base)
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	planGitRun(t, repo, "init", "-q")
	writePlanFile(t, repo, "internal/app/main.go", "package app\n")
	if ignore {
		writePlanFile(t, repo, ".gitignore", "plan-draft/\n")
	}
	planGitRun(t, repo, "add", "internal/app/main.go")
	draft := filepath.Join(repo, "plan-draft")
	writePlanFixture(t, draft)
	return repo, draft
}

func runPlanCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "conveyor", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(planCmd())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"plan"}, args...))
	err := root.Execute()
	return out.String(), err
}

func checkPlanLines(t *testing.T, root string) ([]string, error) {
	t.Helper()
	out, err := runPlanCommand(t, "check", root)
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" && !strings.HasPrefix(line, "plan check:") {
			lines = append(lines, line)
		}
	}
	return lines, err
}

// expectPlanFailure asserts the check failed and printed a line starting with
// prefix and containing each fragment.
func expectPlanFailure(t *testing.T, root, prefix string, fragments ...string) []string {
	t.Helper()
	lines, err := checkPlanLines(t, root)
	if err == nil {
		t.Fatalf("check passed; want failure %q\n%s", prefix, strings.Join(lines, "\n"))
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		matched := true
		for _, fragment := range fragments {
			if !strings.Contains(line, fragment) {
				matched = false
			}
		}
		if matched {
			return lines
		}
	}
	t.Fatalf("no line %q containing %q in:\n%s", prefix, fragments, strings.Join(lines, "\n"))
	return nil
}

func planLinesWith(lines []string, prefix string) []string {
	var found []string
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			found = append(found, line)
		}
	}
	return found
}

// LP-2: a malformed or extra YAML document after a decision's first document
// is an item-level parse failure, never a silently shortened item.
func TestPlanReadMalformedTrailingYAML(t *testing.T) {
	for name, tc := range map[string]struct{ trailer, reason string }{
		"malformed":       {"---\ncontext: [unterminated\n", "decisions/use-cli.yaml: decision YAML: trailing YAML document:"},
		"second document": {"---\ncontext: Another document.\n", "decisions/use-cli.yaml: decision YAML: holds more than one YAML document"},
	} {
		t.Run(name, func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "decisions/use-cli.yaml", planFixtureDecision+tc.trailer)
			expectPlanFailure(t, root, "draft:dec/use-cli: LP-2: "+tc.reason)
			draft := readPlanFixture(t, root)
			if _, err := PlanItemDigest(draft.Item("draft:dec/use-cli")[0]); err == nil {
				t.Fatal("an item with a trailing YAML document has a digest")
			}
		})
	}
}

// REQ-1 / LP-2: the reader takes exactly the layout's paths, keeps notes and
// other files out, and reports layout problems by item.
func TestPlanReadDraftLayout(t *testing.T) {
	root := newPlanFixture(t)
	writePlanFile(t, root, "requirements/req-old.md", "---\nmode: revise\nbase_version: 3\n---\n"+strings.TrimPrefix(planFixtureRequirement, "---\nmode: create\n---\n"))
	writePlanFile(t, root, "requirements/req-old.base.md", "# Old\n")
	writePlanFile(t, root, "requirements/nested/req-x.md", "ignored")
	writePlanFile(t, root, "requirements/readme.txt", "ignored")
	writePlanFile(t, root, "decisions/Bad_Name.yaml", planFixtureDecision)
	writePlanFile(t, root, "decisions/typo.yaml", planFixtureDecision+"supersede: DEC-1\n")
	writePlanFile(t, root, "tasks/gated.md", "---\nrepo: conveyor\nplan_approval: false\n---\nBody.\n")
	writePlanFile(t, root, "system-designs/req-demo.md", planFixtureDesign)
	writePlanFile(t, root, "top-level.md", "ignored")

	draft, diagnostics, err := ReadPlanDraft(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range draft.Items {
		ids = append(ids, item.Layer+" "+item.ID)
	}
	want := []string{
		"requirements req-demo", "requirements req-old",
		"decisions draft:dec/Bad_Name", "decisions draft:dec/typo", "decisions draft:dec/use-cli",
		"system-designs feature-demo", "system-designs req-demo",
		"tasks draft:task/build", "tasks draft:task/docs", "tasks draft:task/gated",
	}
	if strings.Join(ids, "|") != strings.Join(want, "|") {
		t.Fatalf("items = %q\nwant %q", ids, want)
	}
	old := draft.Item("req-old")[0]
	if old.Mode != PlanModeRevise || old.BaseVersion != 3 || !old.HasBase || string(old.Base) != "# Old\n" {
		t.Fatalf("revision item = %+v", old)
	}
	gated := draft.Item("draft:task/gated")[0]
	if gated.Task.PlanApproval == nil || *gated.Task.PlanApproval || gated.Task.MergeApproval != nil {
		t.Fatalf("gates = %v %v", gated.Task.PlanApproval, gated.Task.MergeApproval)
	}
	var rendered []string
	for _, diagnostic := range diagnostics {
		rendered = append(rendered, diagnostic.String())
	}
	joined := strings.Join(rendered, "\n")
	for _, fragment := range []string{
		`draft:dec/Bad_Name: LP-2: decisions/Bad_Name.yaml: draft-local name "Bad_Name" must match`,
		"draft:dec/typo: LP-2: decisions/typo.yaml: decision YAML:",
		"req-demo: LP-2: requirements/req-demo.md: item ID is defined by 2 files",
		"req-demo: LP-2: system-designs/req-demo.md: item ID is defined by 2 files",
	} {
		if !strings.Contains(joined, fragment) {
			t.Fatalf("diagnostics missing %q:\n%s", fragment, joined)
		}
	}
	if len(rendered) != 4 {
		t.Fatalf("diagnostics = %d, want 4:\n%s", len(rendered), joined)
	}
}

// AC-1.1–AC-1.12: one failing fixture per rule; each prints
// `<item-id>: <rule>: <reason>` and exits non-zero.
func TestPlanCheckRules(t *testing.T) {
	requirementBody := func(fence string) string {
		return "---\nmode: create\n---\n# Demo capability\n\nProse.\n\n" + fence
	}
	factoryReason := func(content string) string {
		_, err := pipeline.ParseRequirementDocument(strings.SplitN(content, "---\n", 3)[2])
		if err == nil {
			t.Fatalf("fixture unexpectedly valid: %q", content)
		}
		return err.Error()
	}

	t.Run("AC_1_2", func(t *testing.T) {
		t.Run("not ignored", func(t *testing.T) {
			_, draft := newPlanRepo(t, false)
			expectPlanFailure(t, draft, "draft: AC-1.2: ", "git does not ignore it")
		})
		t.Run("ignored passes", func(t *testing.T) {
			_, draft := newPlanRepo(t, true)
			lines, err := checkPlanLines(t, draft)
			if err != nil || len(lines) != 0 {
				t.Fatalf("ignored draft: err=%v lines=%q", err, lines)
			}
		})
		t.Run("tracked file under ignored directory", func(t *testing.T) {
			repo, draft := newPlanRepo(t, true)
			planGitRun(t, repo, "add", "-f", "plan-draft/notes/review.md")
			expectPlanFailure(t, draft, "draft: AC-1.2: ", "git tracks 1 file(s) in the draft directory: notes/review.md")
		})
		t.Run("git execution failure is not outside", func(t *testing.T) {
			root := newPlanFixture(t)
			t.Setenv("PATH", t.TempDir())
			expectPlanFailure(t, root, "draft: AC-1.2: ", "cannot run git")
		})
	})

	t.Run("AC_1_3", func(t *testing.T) {
		for name, content := range map[string]string{
			"heading":            "---\nmode: create\n---\nDemo capability\n\n```conveyor:requirements\n- id: REQ-1\n  statement: The CLI shall work.\n```\n",
			"missing fence":      requirementBody("No block.\n"),
			"duplicate fences":   requirementBody("```conveyor:requirements\n- id: REQ-1\n  statement: A shall b.\n```\n\n```conveyor:requirements\n- id: REQ-2\n  statement: A shall b.\n```\n"),
			"near-miss fence":    requirementBody("```conveyor:requirement\n- id: REQ-1\n  statement: A shall b.\n```\n"),
			"identifier outside": requirementBody("REQ-1: stray.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: A shall b.\n```\n"),
			"duplicate id":       requirementBody("```conveyor:requirements\n- id: REQ-1\n  statement: A shall b.\n- id: REQ-1\n  statement: C shall d.\n```\n"),
			"wrong parent":       requirementBody("```conveyor:requirements\n- id: REQ-1\n  statement: A shall b.\n  acceptance_criteria:\n    - id: AC-2.1\n      statement: X shall y.\n```\n"),
			"incomplete story":   requirementBody("```conveyor:requirements\n- id: REQ-1\n  statement: A shall b.\n  user_story:\n    as_a: operator\n    i_want: drafts\n```\n"),
		} {
			t.Run(name, func(t *testing.T) {
				root := newPlanFixture(t)
				writePlanFile(t, root, "requirements/req-demo.md", content)
				expectPlanFailure(t, root, "req-demo: AC-1.3: "+factoryReason(content))
			})
		}
		t.Run("criterion without shall", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "requirements/req-demo.md", strings.Replace(planFixtureRequirement, "the CLI shall print", "the CLI prints", 1))
			expectPlanFailure(t, root, `req-demo: AC-1.3: acceptance criterion AC-1.1 contains no "shall"`)
		})
	})

	t.Run("AC_1_4", func(t *testing.T) {
		designWith := func(fence string) string {
			return "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" + fence
		}
		for name, tc := range map[string]struct{ file, content, reason string }{
			"missing governs":  {"feature-demo", designWith("No fence.\n"), "system design must contain exactly one conveyor:governs fence"},
			"two governs":      {"feature-demo", designWith("```conveyor:governs\n- repo: a\n  paths: [x/**]\n```\n\n```conveyor:governs\n- repo: b\n  paths: [y/**]\n```\n"), "system design must contain exactly one conveyor:governs fence"},
			"character class":  {"feature-demo", designWith("```conveyor:governs\n- repo: a\n  paths:\n    - src/[ab]/*.go\n```\n"), `governed path glob "src/[ab]/*.go" uses unsupported character-class syntax`},
			"missing category": {"feature-demo", strings.Replace(planFixtureDesign, "category: Feature design\n", "", 1), "system design id, title, and category are required"},
			"invalid id":       {"bad+id", planFixtureDesign, "system design id must use letters, numbers, dot, underscore, or hyphen"},
		} {
			t.Run(name, func(t *testing.T) {
				root := newPlanFixture(t)
				writePlanFile(t, root, "system-designs/"+tc.file+".md", tc.content)
				expectPlanFailure(t, root, tc.file+": AC-1.4: "+tc.reason)
			})
		}
		// req-task-authority-boundary AC-5.1: a declared repository with an
		// empty path list passes, with no glob warning, inside and outside a
		// repository whose name the fence declares.
		emptyList := strings.Replace(planFixtureDesign, "- repo: elsewhere\n  paths:\n    - src/**\n", "- repo: repo\n  paths: []\n", 1)
		t.Run("empty path list outside git", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "system-designs/feature-demo.md", emptyList)
			if lines, err := checkPlanLines(t, root); err != nil || len(lines) != 0 {
				t.Fatalf("empty path list refused: %v %q", err, lines)
			}
		})
		t.Run("empty path list inside its repository", func(t *testing.T) {
			_, draft := newPlanRepo(t, true)
			writePlanFile(t, draft, "system-designs/feature-demo.md", emptyList)
			if lines, err := checkPlanLines(t, draft); err != nil || len(lines) != 0 {
				t.Fatalf("empty path list refused: %v %q", err, lines)
			}
		})
		for name, tc := range map[string]struct{ fence, reason string }{
			"absent path list":       {"```conveyor:governs\n- repo: a\n```\n", `governed repository "a" must declare a paths list`},
			"no repository":          {"```conveyor:governs\n[]\n```\n", "conveyor:governs must declare at least one repository scope"},
			"two fences, both empty": {"```conveyor:governs\n- repo: a\n  paths: []\n```\n\n```conveyor:governs\n- repo: b\n  paths: []\n```\n", "system design must contain exactly one conveyor:governs fence"},
			"escaping glob":          {"```conveyor:governs\n- repo: a\n  paths: [../secret]\n```\n", `governed path "../secret" must be repository-relative`},
		} {
			t.Run(name, func(t *testing.T) {
				root := newPlanFixture(t)
				writePlanFile(t, root, "system-designs/feature-demo.md", designWith(tc.fence))
				expectPlanFailure(t, root, "feature-demo: AC-1.4: "+tc.reason)
			})
		}
	})

	t.Run("AC_1_5", func(t *testing.T) {
		for name, decision := range map[string]string{
			"no citation":            "statement: Check drafts.\ncontext: Operators asked.\nalternatives_rejected: None.\n",
			"document without id":    "statement: Check drafts for req-demo.\ncontext: Operators asked.\nalternatives_rejected: None.\n",
			"identifier without doc": "statement: Check drafts for REQ-1.\ncontext: Operators asked.\nalternatives_rejected: None.\n",
		} {
			t.Run(name, func(t *testing.T) {
				root := newPlanFixture(t)
				writePlanFile(t, root, "decisions/use-cli.yaml", decision)
				expectPlanFailure(t, root, "draft:dec/use-cli: AC-1.5: statement and context cite no requirement")
			})
		}
		t.Run("decision content uses factory reason", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "decisions/use-cli.yaml", "statement: Check drafts per req-demo REQ-1.\ncontext: req-demo AC-1.1.\n")
			reason := core.ValidateDecision(core.Decision{Statement: "x", Context: "y", Origin: core.DecisionOriginOperator}).Error()
			expectPlanFailure(t, root, "draft:dec/use-cli: LP-3: "+reason)
		})
	})

	t.Run("AC_1_6", func(t *testing.T) {
		root := newPlanFixture(t)
		writePlanFile(t, root, "tasks/build.md", strings.Replace(planFixtureBuildTask, "following draft:dec/use-cli.", "following draft:dec/use, draft:dec/use-cli-extra, draft:task/missing and xdraft:dec/nope.", 1))
		lines := expectPlanFailure(t, root, "draft:task/build: AC-1.6: cites draft:dec/use, which the draft does not define")
		expectPlanFailure(t, root, "draft:task/build: AC-1.6: cites draft:dec/use-cli-extra,")
		expectPlanFailure(t, root, "draft:task/build: AC-1.6: cites draft:task/missing,")
		if got := planLinesWith(lines, "draft:task/build: AC-1.6:"); len(got) != 3 {
			t.Fatalf("AC-1.6 lines = %q", got)
		}
		root = newPlanFixture(t)
		writePlanFile(t, root, "tasks/docs.md", strings.Replace(planFixtureDocsTask, "[draft:task/build]", "[draft:task/absent]", 1))
		expectPlanFailure(t, root, "draft:task/docs: AC-1.6: cites draft:task/absent,")
	})

	t.Run("AC_1_7", func(t *testing.T) {
		twoCriteria := strings.Replace(planFixtureRequirement, "      statement: When a draft is checked, the CLI shall print failures.\n", "      statement: When a draft is checked, the CLI shall print failures.\n    - id: AC-1.2\n      statement: When a check fails, the CLI shall exit non-zero.\n", 1)
		t.Run("added criterion uncited", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "requirements/req-demo.md", twoCriteria)
			lines := expectPlanFailure(t, root, "req-demo: AC-1.7: acceptance criterion AC-1.2 is added and no task item cites it")
			if got := planLinesWith(lines, "req-demo: AC-1.7:"); len(got) != 1 {
				t.Fatalf("AC-1.7 lines = %q", got)
			}
		})
		t.Run("range citation covers", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "requirements/req-demo.md", twoCriteria)
			writePlanFile(t, root, "tasks/build.md", strings.Replace(planFixtureBuildTask, "req-demo AC-1.1", "req-demo AC-1.1–AC-1.2", 1))
			if lines, err := checkPlanLines(t, root); err != nil {
				t.Fatalf("range citation: %v %q", err, lines)
			}
		})
		t.Run("revision compares with base", func(t *testing.T) {
			root := newPlanFixture(t)
			base := strings.TrimPrefix(twoCriteria, "---\nmode: create\n---\n")
			revised := strings.Replace(base, "the CLI shall print failures.", "the CLI shall print every failure.", 1)
			revised = strings.Replace(revised, "the CLI shall exit non-zero.\n", "the CLI shall exit non-zero.\n    - id: AC-1.3\n      statement: When a check passes, the CLI shall exit zero.\n", 1)
			writePlanFile(t, root, "requirements/req-demo.md", "---\nmode: revise\nbase_version: 2\n---\n"+revised)
			writePlanFile(t, root, "requirements/req-demo.base.md", base)
			writePlanFile(t, root, "tasks/build.md", strings.Replace(planFixtureBuildTask, "req-demo AC-1.1", "req-demo REQ-1", 1))
			lines := expectPlanFailure(t, root, "req-demo: AC-1.7: acceptance criterion AC-1.1 is reworded relative to the base version and no task item cites it")
			expectPlanFailure(t, root, "req-demo: AC-1.7: acceptance criterion AC-1.3 is added relative to the base version")
			if got := planLinesWith(lines, "req-demo: AC-1.7:"); len(got) != 2 {
				t.Fatalf("unchanged AC-1.2 must not fail: %q", got)
			}
		})
		t.Run("same criterion ID in another document", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "requirements/req-other.md", planFixtureRequirement)
			lines := expectPlanFailure(t, root, "req-other: AC-1.7: acceptance criterion AC-1.1 is added")
			if got := planLinesWith(lines, "req-demo: AC-1.7:"); len(got) != 0 {
				t.Fatalf("req-demo is cited: %q", got)
			}
		})
		t.Run("external requirement citation is not credited to a draft requirement", func(t *testing.T) {
			for name, body := range map[string]string{
				"after draft mention":  "Implement req-demo AC-1.1 following draft:dec/use-cli. Separately implement req-external AC-1.2.\n",
				"before draft mention": "Implement req-external AC-1.2 first, then req-demo AC-1.1 following draft:dec/use-cli.\n",
				"listed requirement":   "Cover AC-1.1 as draft:dec/use-cli decides. Separately implement req-external AC-1.2.\n",
			} {
				t.Run(name, func(t *testing.T) {
					root := newPlanFixture(t)
					writePlanFile(t, root, "requirements/req-demo.md", twoCriteria)
					writePlanFile(t, root, "tasks/build.md", "---\nrepo: conveyor\nrequirement_ids: [req-demo]\n---\n"+body)
					lines := expectPlanFailure(t, root, "req-demo: AC-1.7: acceptance criterion AC-1.2 is added and no task item cites it")
					if got := planLinesWith(lines, "req-demo: AC-1.7:"); len(got) != 1 {
						t.Fatalf("AC-1.1 is cited; only AC-1.2 may fail: %q", got)
					}
				})
			}
		})
		t.Run("requirement_ids attribute leading criteria", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "tasks/build.md", "---\nrepo: conveyor\nrequirement_ids: [req-demo]\n---\nCover AC-1.1 as draft:dec/use-cli decides.\n")
			if lines, err := checkPlanLines(t, root); err != nil {
				t.Fatalf("requirement_ids attribution: %v %q", err, lines)
			}
		})
		t.Run("no tasks", func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "requirements/req-demo.md", twoCriteria)
			for _, name := range []string{"build", "docs"} {
				if err := os.Remove(filepath.Join(root, "tasks", name+".md")); err != nil {
					t.Fatal(err)
				}
			}
			if lines, err := checkPlanLines(t, root); err != nil {
				t.Fatalf("draft without tasks: %v %q", err, lines)
			}
		})
	})

	t.Run("AC_1_8", func(t *testing.T) {
		repo, draft := newPlanRepo(t, true)
		// The containing repository is named by its directory and by its
		// origin's last path segment.
		planGitRun(t, repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
		writePlanFile(t, draft, "system-designs/feature-demo.md", strings.Replace(planFixtureDesign, "- repo: elsewhere\n  paths:\n    - src/**\n", "- repo: repo\n  paths:\n    - internal/**\n    - web/**\n- repo: widget\n  paths:\n    - internal/app/*.go\n    - docs/*.md\n- repo: elsewhere\n  paths:\n    - nothing/**\n", 1))
		lines, err := checkPlanLines(t, draft)
		if err != nil {
			t.Fatalf("warning-only draft failed: %v %q", err, lines)
		}
		want := []string{
			`warning: feature-demo: AC-1.8: glob "web/**" matches no file git tracks in repository "repo"`,
			`warning: feature-demo: AC-1.8: glob "docs/*.md" matches no file git tracks in repository "widget"`,
		}
		if strings.Join(lines, "\n") != strings.Join(want, "\n") {
			t.Fatalf("lines = %q\nwant %q", lines, want)
		}
	})

	t.Run("AC_1_9", func(t *testing.T) {
		root := newPlanFixture(t)
		writePlanFile(t, root, "tasks/build.md", strings.Replace(planFixtureBuildTask, "repo: conveyor\n", "", 1))
		expectPlanFailure(t, root, "draft:task/build: AC-1.9: the task names no repository (repo)")
		root = newPlanFixture(t)
		writePlanFile(t, root, "tasks/docs.md", "---\nrepo: conveyor\n---\n\n  \n")
		expectPlanFailure(t, root, "draft:task/docs: AC-1.9: the task body is empty")
		root = newPlanFixture(t)
		writePlanFile(t, root, "tasks/build.md", strings.Replace(planFixtureBuildTask, "repo: conveyor\n", "repo: conveyor\ndepends_on: [draft:task/docs]\n", 1))
		writePlanFile(t, root, "tasks/self.md", "---\nrepo: conveyor\ndepends_on: [draft:task/self]\n---\nLoop.\n")
		writePlanFile(t, root, "tasks/server-id.md", "---\nrepo: conveyor\ndepends_on: [261020-abc123]\n---\nWrong reference.\n")
		lines := expectPlanFailure(t, root, "draft:task/build: AC-1.9: depends_on forms a cycle among draft:task/build, draft:task/docs")
		expectPlanFailure(t, root, "draft:task/docs: AC-1.9: depends_on forms a cycle among draft:task/build, draft:task/docs")
		expectPlanFailure(t, root, "draft:task/self: AC-1.9: depends_on forms a cycle among draft:task/self")
		expectPlanFailure(t, root, `draft:task/server-id: LP-2: depends_on entry "261020-abc123" is not a draft-local task ID`)
		if len(planLinesWith(lines, "draft:task/")) != 4 {
			t.Fatalf("lines = %q", lines)
		}
	})

	t.Run("AC_1_10", func(t *testing.T) {
		body := strings.TrimPrefix(planFixtureRequirement, "---\nmode: create\n---\n")
		root := newPlanFixture(t)
		writePlanFile(t, root, "requirements/req-demo.md", "---\nmode: revise\n---\n"+body)
		writePlanFile(t, root, "requirements/req-demo.base.md", body)
		expectPlanFailure(t, root, "req-demo: AC-1.10: a revision records no base_version")
		root = newPlanFixture(t)
		writePlanFile(t, root, "requirements/req-demo.md", "---\nmode: revise\nbase_version: 4\n---\n"+body)
		expectPlanFailure(t, root, "req-demo: AC-1.10: a revision holds no copy of its base version; write requirements/req-demo.base.md")
		root = newPlanFixture(t)
		writePlanFile(t, root, "requirements/req-demo.md", "---\nmode: revise\nbase_version: 4\n---\n"+body)
		writePlanFile(t, root, "requirements/req-demo.base.md", "Not a requirement\n")
		expectPlanFailure(t, root, "req-demo: AC-1.10: the base copy requirements/req-demo.base.md is not a valid requirement: requirement content must begin")
		root = newPlanFixture(t)
		writePlanFile(t, root, "system-designs/feature-demo.md", "---\nmode: revise\nbase_version: 2\n---\n"+strings.SplitN(planFixtureDesign, "---\n", 3)[2])
		writePlanFile(t, root, "system-designs/feature-demo.base.md", "\n")
		expectPlanFailure(t, root, "feature-demo: AC-1.10: the base copy system-designs/feature-demo.base.md is empty")
	})

	t.Run("AC_1_11", func(t *testing.T) {
		root := newPlanFixture(t)
		writePlanFile(t, root, "requirements/req-demo.md", strings.Replace(planFixtureRequirement, "keeps drafts local.", "keeps drafts local per draft:dec/use-cli and feature-demo; feature-demo.go and feature-demo-x are not citations.", 1))
		writePlanFile(t, root, "decisions/use-cli.yaml", planFixtureDecision+"alternatives_rejected: Skipping draft:task/build was rejected.\n")
		lines := expectPlanFailure(t, root, "req-demo: AC-1.11: cites draft:dec/use-cli, an item of the later decisions layer")
		expectPlanFailure(t, root, "req-demo: AC-1.11: cites feature-demo, an item of the later system-designs layer")
		if got := planLinesWith(lines, "req-demo: AC-1.11:"); len(got) != 2 {
			t.Fatalf("token boundaries: %q", got)
		}
		root = newPlanFixture(t)
		writePlanFile(t, root, "decisions/use-cli.yaml", "statement: Check drafts per req-demo REQ-1 after draft:task/build.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n")
		expectPlanFailure(t, root, "draft:dec/use-cli: AC-1.11: cites draft:task/build, an item of the later tasks layer")
		root = newPlanFixture(t)
		writePlanFile(t, root, "decisions/alpha.yaml", "statement: Alpha per req-demo REQ-1 and draft:dec/beta.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n")
		writePlanFile(t, root, "decisions/beta.yaml", "statement: Beta per req-demo REQ-1.\ncontext: req-demo AC-1.1 and draft:dec/alpha.\nalternatives_rejected: Not draft:dec/use-cli.\n")
		expectPlanFailure(t, root, "draft:dec/alpha: AC-1.11: cites draft:dec/beta; draft-local decision citations form a cycle among draft:dec/alpha, draft:dec/beta")
		expectPlanFailure(t, root, "draft:dec/beta: AC-1.11: cites draft:dec/alpha; draft-local decision citations form a cycle among draft:dec/alpha, draft:dec/beta")
	})

	t.Run("AC_1_12", func(t *testing.T) {
		for name, tc := range map[string]struct{ value, reason string }{
			"list":        {"[DEC-1, DEC-2]", "supersedes must name one DEC-n, not a list"},
			"two ids":     {`"DEC-1, DEC-2"`, `supersedes must name exactly one DEC-n, not "DEC-1, DEC-2"`},
			"draft-local": {"draft:dec/use-cli", "supersedes names draft-local decision draft:dec/use-cli; it must name one DEC-n"},
			"null":        {"null", "supersedes must name one DEC-n, not a null value"},
		} {
			t.Run(name, func(t *testing.T) {
				root := newPlanFixture(t)
				writePlanFile(t, root, "decisions/other.yaml", planFixtureDecision+"supersedes: "+tc.value+"\n")
				expectPlanFailure(t, root, "draft:dec/other: AC-1.12: "+tc.reason)
			})
		}
		root := newPlanFixture(t)
		writePlanFile(t, root, "decisions/other.yaml", planFixtureDecision+"supersedes: DEC-5\n")
		if lines, err := checkPlanLines(t, root); err != nil {
			t.Fatalf("one DEC-n: %v %q", err, lines)
		}
	})

	t.Run("independent failures accumulate", func(t *testing.T) {
		root := newPlanFixture(t)
		writePlanFile(t, root, "tasks/build.md", "---\nrequirement_ids: [req-demo]\n---\n\n")
		writePlanFile(t, root, "decisions/use-cli.yaml", "statement: x\ncontext: y\nalternatives_rejected: z\nsupersedes: [DEC-1]\n")
		lines := expectPlanFailure(t, root, "draft:dec/use-cli: AC-1.5:")
		for _, prefix := range []string{"draft:dec/use-cli: AC-1.12:", "draft:task/build: AC-1.9: the task names no repository", "draft:task/build: AC-1.9: the task body is empty", "req-demo: AC-1.7:"} {
			if len(planLinesWith(lines, prefix)) != 1 {
				t.Fatalf("missing %q in %q", prefix, lines)
			}
		}
		if !sort.SliceIsSorted(lines, func(i, j int) bool { return planLayerRankOfLine(lines[i]) < planLayerRankOfLine(lines[j]) }) {
			t.Fatalf("lines not in layer order: %q", lines)
		}
	})
}

func planLayerRankOfLine(line string) int {
	switch {
	case strings.HasPrefix(line, "req-"):
		return 0
	case strings.HasPrefix(line, "draft:dec/"):
		return 1
	case strings.HasPrefix(line, "draft:task/"):
		return 3
	}
	return 2
}

// AC-1.1: a passing draft inside an ignored repository directory exits zero
// and prints no failure line.
func TestPlanCheckPassingDraft(t *testing.T) {
	_, draft := newPlanRepo(t, true)
	out, err := runPlanCommand(t, "check", draft)
	if err != nil || strings.TrimSpace(out) != "plan check: 5 item(s) passed with 0 warning(s)" {
		t.Fatalf("passing draft: err=%v out=%q", err, out)
	}
}

// AC-1.8: warnings alone never fail the check.
func TestPlanCheckWarningOnly(t *testing.T) {
	_, draft := newPlanRepo(t, true)
	writePlanFile(t, draft, "system-designs/feature-demo.md", strings.Replace(planFixtureDesign, "repo: elsewhere", "repo: repo", 1))
	out, err := runPlanCommand(t, "check", draft)
	if err != nil {
		t.Fatalf("warning-only draft failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, `warning: feature-demo: AC-1.8: glob "src/**" matches no file git tracks in repository "repo"`) || !strings.Contains(out, "passed with 1 warning(s)") {
		t.Fatalf("output = %q", out)
	}
}

// planLongDecision is the fixture decision, still cited and valid, grown to
// 506 words in short sentences: 20 fixture words and 54 nine-word pairs.
var planLongDecision = "statement: Check drafts in the CLI, as req-demo REQ-1 requires.\ncontext: req-demo AC-1.1 needs an offline check." +
	strings.Repeat(" Long ones take time. Short drafts stay easy reading.", 54) + "\nalternatives_rejected: A server-side check was rejected.\n"

const planLongDecisionWarning = "warning: draft:dec/use-cli: size: This decision has 506 words (guideline: 500). Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria."

// A draft whose only problem is a 506-word decision prints one size warning,
// exits zero, and opens no network connection.
func TestPlanCheckSizeWarning(t *testing.T) {
	var requests atomic.Int32
	transport := planFailingTransport{t: t, requests: &requests}
	previousTransport, previousClient := http.DefaultTransport, http.DefaultClient.Transport
	http.DefaultTransport, http.DefaultClient.Transport = transport, transport
	t.Cleanup(func() { http.DefaultTransport, http.DefaultClient.Transport = previousTransport, previousClient })

	_, draft := newPlanRepo(t, true)
	writePlanFile(t, draft, "decisions/use-cli.yaml", planLongDecision)
	out, err := runPlanCommand(t, "check", draft)
	if err != nil {
		t.Fatalf("size warning failed the check: %v\n%s", err, out)
	}
	want := planLongDecisionWarning + "\nplan check: 5 item(s) passed with 1 warning(s)"
	if strings.TrimSpace(out) != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
	if requests.Load() != 0 {
		t.Fatalf("plan check made %d request(s)", requests.Load())
	}
}

// planPlaybookArchitecture returns the architecture decision item that the
// shipped planning playbook shows, with its citation pointed at the fixture.
func planPlaybookArchitecture(t *testing.T) string {
	t.Helper()
	playbook, err := embeddedSkills.ReadFile("skills_assets/conveyor-plan/conveyor-planning.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(playbook), "````yaml\n")
	example, _, closed := strings.Cut(rest, "````\n")
	if !found || !closed || strings.Count(example, "`req-report-export` REQ-1") != 1 {
		t.Fatalf("the planning playbook lost its architecture decision example: %q", example)
	}
	return strings.Replace(example, "`req-report-export`", "req-demo", 1)
}

// The example that agents copy passes the check with no warning, and the check
// reads it as an architecture decision: 600 more words stay under the limit,
// and a large diagram adds nothing.
func TestPlanCheckArchitectureDecisionExample(t *testing.T) {
	example := planPlaybookArchitecture(t)
	grown := strings.Replace(example, "  ## Target state\n", "  "+strings.Repeat("Short words stay easy. ", 150)+"\n\n  ## Target state\n", 1)
	diagram := strings.Replace(grown, "  flowchart LR\n", "  flowchart LR\n"+strings.Repeat("    one --> two\n", 500), 1)
	for name, item := range map[string]string{"as shown": example, "grown": grown, "large diagram": diagram} {
		_, draft := newPlanRepo(t, true)
		writePlanFile(t, draft, "decisions/use-cli.yaml", item)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil || strings.TrimSpace(out) != "plan check: 5 item(s) passed with 0 warning(s)" {
			t.Errorf("%s: err=%v out=%q", name, err, out)
		}
	}
	_, draft := newPlanRepo(t, true)
	writePlanFile(t, draft, "decisions/use-cli.yaml", strings.Replace(grown, "## Rollback plan", "## Rollback", 1))
	out, err := runPlanCommand(t, "check", draft)
	if err != nil || !strings.Contains(out, "size: This decision has ") || !strings.Contains(out, "(guideline: 500)") {
		t.Errorf("missing section: err=%v out=%q", err, out)
	}
}

// AC-1.2: a draft outside every git working tree passes the git rule.
func TestPlanCheckOutsideGit(t *testing.T) {
	root := newPlanFixture(t)
	out, err := runPlanCommand(t, "check", root)
	if err != nil || strings.Contains(out, "AC-1.2") {
		t.Fatalf("outside git: err=%v out=%q", err, out)
	}
}

type planFailingTransport struct {
	t        *testing.T
	requests *atomic.Int32
}

func (f planFailingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.requests.Add(1)
	f.t.Errorf("plan command made a network request: %s %s", r.Method, r.URL)
	return nil, http.ErrUseLastResponse
}

// AC-1.1, AC-4.1, DEC-69: check, approve, and status make no network request,
// including when they fail.
func TestPlanCommandsOffline(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusTeapot)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "token")
	transport := planFailingTransport{t: t, requests: &requests}
	previousTransport, previousClient := http.DefaultTransport, http.DefaultClient.Transport
	http.DefaultTransport, http.DefaultClient.Transport = transport, transport
	t.Cleanup(func() { http.DefaultTransport, http.DefaultClient.Transport = previousTransport, previousClient })

	root := newPlanFixture(t)
	if _, err := runPlanCommand(t, "check", root); err != nil {
		t.Fatalf("check: %v", err)
	}
	draft, _, err := ReadPlanDraft(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := PlanItemDigest(draft.Item("req-demo")[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runPlanCommand(t, "approve", root, "req-demo@"+digest); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := runPlanCommand(t, "approve", root, "draft:task/none@sha256:00"); err == nil {
		t.Fatal("approve of an unknown item succeeded")
	}
	if _, err := runPlanCommand(t, "status", root); err != nil {
		t.Fatalf("status: %v", err)
	}
	writePlanFile(t, root, "tasks/build.md", "---\nrepo: x\n---\n")
	if _, err := runPlanCommand(t, "check", root); err == nil {
		t.Fatal("failing check passed")
	}
	if requests.Load() != 0 {
		t.Fatalf("plan commands made %d request(s)", requests.Load())
	}
}

// The plan group has exactly the commands that its confirmed decision names.
func TestPlanCommandRegistration(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	registered := false
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "AddCommand" {
			return true
		}
		if receiver, ok := selector.X.(*ast.Ident); !ok || receiver.Name != "root" {
			return true
		}
		for _, arg := range call.Args {
			if inner, ok := arg.(*ast.CallExpr); ok {
				if ident, ok := inner.Fun.(*ast.Ident); ok && ident.Name == "planCmd" {
					registered = true
				}
			}
		}
		return true
	})
	if !registered {
		t.Fatal("main.go root.AddCommand does not register planCmd()")
	}
	var names []string
	for _, command := range planCmd().Commands() {
		names = append(names, command.Name())
	}
	if strings.Join(names, ",") != "approve,check,drop,migrate,push,status" {
		t.Fatalf("plan subcommands = %q", names)
	}
}

func TestShortDocExcludedDetailWarnings(t *testing.T) {
	t.Run("positive warnings for API list, schema, constant, and implementation step", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		design := "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" +
			"- GET /v1/tasks\n- POST /v1/tasks\n\n" +
			"CREATE TABLE tasks (id TEXT PRIMARY KEY);\n\n" +
			"MAX_RETRY_COUNT = 5\n\n" +
			"Edit cmd/conveyor/plan_check.go to wire the helper.\n\n" +
			"Links: req-demo REQ-1, draft:dec/use-cli.\n\n" +
			"```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
		writePlanFile(t, draft, "system-designs/feature-demo.md", design)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("excluded-detail warnings failed check: %v\n%s", err, out)
		}
		for _, want := range []string{
			"warning: feature-demo: short-docs: possible excluded detail: API endpoint or RPC list",
			"warning: feature-demo: short-docs: possible excluded detail: table or column schema",
			"warning: feature-demo: short-docs: possible excluded detail: code-level constant or threshold",
			"warning: feature-demo: short-docs: possible excluded detail: implementation step citing source files",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing warning %q in:\n%s", want, out)
			}
		}
	})

	t.Run("negative case ignores fenced code blocks and ordinary prose", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		design := "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" +
			"HTTP requests stay offline. Only one endpoint GET /v1/health is mentioned in prose.\n\n" +
			"```sql\nCREATE TABLE ignored (id TEXT PRIMARY KEY);\nMAX_RETRY_COUNT = 9\n```\n\n" +
			"```text\nGET /v1/a\nPOST /v1/b\nEdit cmd/conveyor/main.go to do work.\n```\n\n" +
			"Links: req-demo REQ-1, draft:dec/use-cli.\n\n" +
			"```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
		writePlanFile(t, draft, "system-designs/feature-demo.md", design)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("negative case failed: %v\n%s", err, out)
		}
		if strings.Contains(out, "short-docs") {
			t.Fatalf("unexpected short-docs warning:\n%s", out)
		}
	})
}

func TestShortDocDesignProse(t *testing.T) {
	const (
		apiList   = "possible excluded detail: API endpoint or RPC list"
		constant  = "possible excluded detail: code-level constant or threshold"
		implStep  = "possible excluded detail: implementation step"
		citations = "inline citation(s) outside Links: "
		schema    = "possible excluded detail: table or column schema"
	)
	for _, tc := range []struct {
		name, prose, want string
	}{
		{"heading after the Links section", "## Links\n\n- req-demo REQ-1, AC-1.1.\n\n## Rules under DEC-42\n\nKeeps drafts local.", citations + "DEC-42\n"},
		{"headings inside the Links section", "## Links\n\n### Decisions such as DEC-42\n\n- req-demo REQ-1.", ""},
		{"limit assignment", "The client uses retry_limit = 5.", constant},
		{"camel case limit assignment", "The client uses `retryLimit := 5`.", constant},
		{"threshold literal", "threshold: 250ms", constant},
		{"number in ordinary prose", "The retry limit is 5 attempts, and 3 people can wait.", ""},
		{"numbered routes", "1. GET /tasks\n2. POST /tasks", apiList},
		{"numbered routes with parentheses", "1) GET /tasks\n2) POST /tasks", apiList},
		{"single numbered route", "1. GET /tasks\n2. Show the answer.", ""},
		{"fenced numbered routes", "```text\n1. GET /tasks\n2. POST /tasks\n```", ""},
		{"indented marker does not close a fence", "```text\n    ```\nMAX_RETRY_COUNT = 9\n```\n\nKeeps drafts local.", ""},
		{"prose after the real closing fence", "```text\n    ```\n```\n\nMAX_RETRY_COUNT = 9", constant},
		{"function edit instruction", "Edit CheckPlanDraft() to add the check.", implStep},
		{"function named without an edit", "The check runs in CheckPlanDraft() before each push.", ""},
		{"prose after a block on a list item line", "- ~~~text\n  code\n  ~~~\n\nMAX_RETRY_COUNT = 9", constant},
		{"block on a bullet item line", "- ~~~text\n  MAX_RETRY_COUNT = 9\n  ~~~\n\nKeeps drafts local.", ""},
		{"block on a numbered item line", "1. ```go\n   MAX_RETRY_COUNT = 9\n   ```\n\nKeeps drafts local.", ""},
		{"other marker does not close a list item block", "- ~~~text\n  ```\nMAX_RETRY_COUNT = 9\n  ~~~\n\nKeeps drafts local.", ""},
		{"list item that only mentions a marker", "- Use ~~~ to open a block.\n\nMAX_RETRY_COUNT = 9", constant},
		{"dash underlined heading ends the Links section", "## Links\n\n- req-demo REQ-1.\n\nRules\n-----\n\nKeeps DEC-42 local.", citations + "DEC-42\n"},
		{"equals underlined heading starts a Links section", "Links\n=====\n\n- req-demo REQ-1, DEC-42.", ""},
		{"thematic break stays inside the Links section", "## Links\n\n- req-demo REQ-1.\n\n---\n\nSee DEC-42.", ""},
		{"table lines split by a code block", "| column | type |\n```text\nexample\n```\n| --- | --- |", ""},
		{"table lines next to each other", "| column | type |\n| --- | --- |", schema},
		{"negative limit assignment", "retry_limit = -1", constant},
		{"negative threshold literal", "threshold: -0.5", constant},
		{"negative constant assignment", "MAX_RETRY_COUNT = -1", constant},
		{"signed number in ordinary prose", "The limit is -1 in tests, and the limit is 5 in production.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, draft := newPlanRepo(t, true)
			writePlanFile(t, draft, "system-designs/feature-demo.md",
				"---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n"+tc.prose+"\n\n"+
					"Links: req-demo REQ-1, draft:dec/use-cli.\n\n"+
					"```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n")
			out, err := runPlanCommand(t, "check", draft)
			if err != nil {
				t.Fatalf("warning failed the check: %v\n%s", err, out)
			}
			got := strings.Count(out, "short-docs:")
			if tc.want == "" && got != 0 {
				t.Errorf("unexpected short-docs warning:\n%s", out)
			}
			if tc.want != "" && (got != 1 || !strings.Contains(out, "warning: feature-demo: short-docs: "+tc.want)) {
				t.Errorf("want only the warning %q in:\n%s", tc.want, out)
			}
		})
	}
}

func TestShortDocStructuralCeilings(t *testing.T) {
	t.Run("requirement prose bullet ceiling", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		var b strings.Builder
		b.WriteString("---\nmode: create\n---\n# Demo capability\n\n")
		for i := 1; i <= 11; i++ {
			b.WriteString("- Bullet item.\n")
		}
		b.WriteString("\n```conveyor:requirements\n- id: REQ-1\n  statement: The CLI shall check drafts.\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: When a draft is checked, the CLI shall print failures.\n```\n")
		writePlanFile(t, draft, "requirements/req-demo.md", b.String())
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("bullet ceiling failed check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warning: req-demo: short-docs: requirement prose has 11 bullet items (guideline: 10). Consider splitting broad scope or moving detail to code rather than squeezing prose.") {
			t.Fatalf("missing bullet warning:\n%s", out)
		}
	})

	t.Run("decision bullet ceiling complements numbered rule check", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		dec := "statement: |\n  Check drafts in the CLI, as req-demo REQ-1 requires.\n" +
			"  - Rule one.\n  - Rule two.\n  - Rule three.\n  - Rule four.\n  - Rule five.\n  - Rule six.\n" +
			"context: req-demo AC-1.1 needs an offline check.\n" +
			"alternatives_rejected: A server-side check was rejected.\n"
		writePlanFile(t, draft, "decisions/use-cli.yaml", dec)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("decision bullet ceiling failed check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warning: draft:dec/use-cli: short-docs: decision statement has 6 list items (6 bullet, 0 numbered; guideline: 5). Consider splitting the decision or moving detail to code rather than squeezing prose.") {
			t.Fatalf("missing decision bullet warning:\n%s", out)
		}
	})

	t.Run("preserves sentence-length warning verbatim", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		longSentence := strings.Repeat("word ", 37) + "end."
		dec := "statement: Check drafts in the CLI, as req-demo REQ-1 requires.\n" +
			"context: req-demo AC-1.1 needs an offline check. " + longSentence + "\n" +
			"alternatives_rejected: A server-side check was rejected.\n"
		writePlanFile(t, draft, "decisions/use-cli.yaml", dec)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("sentence warning failed check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warning: draft:dec/use-cli: size: 1 sentence has over 35 words (longest: 38). Split run-on sentences for clarity rather than compressing into shorthand.") {
			t.Fatalf("missing preserved sentence warning:\n%s", out)
		}
	})
}

// Each structure warning appears for the shape it names, stays quiet for the
// shapes beside it, and never fails the check.
func TestShortDocRequirementStructure(t *testing.T) {
	const (
		prefix   = "warning: req-demo: short-docs: "
		packed   = prefix + "more than one sentence in %s. Split peer concepts into separate requirement statements, or move testable behavior into acceptance criteria."
		order    = prefix + "%s comes after %s. List the statements in number order, and keep each confirmed statement's number."
		noneYet  = prefix + "this new requirement has no acceptance criteria. Add criteria for the behaviors that prove the capability."
		someLack = prefix + "no acceptance criteria in %s. Add criteria for the behaviors that prove the capability."
	)
	type entry struct {
		id, statement string
		criterion     bool
	}
	one := func(statement string) []entry { return []entry{{"REQ-1", statement, true}} }
	for _, tc := range []struct {
		name    string
		revise  bool
		entries []entry
		want    []string
	}{
		{"ordered single sentences with criteria", false, []entry{{"REQ-1", "The CLI checks drafts.", true}, {"REQ-2", "The CLI pushes drafts.", true}}, nil},
		{"several sentences", false, []entry{{"REQ-1", "The CLI checks drafts. It also pushes them.", true}, {"REQ-2", "One sentence.", true}, {"REQ-3", "Is it ready? Push it!", true}}, []string{fmt.Sprintf(packed, "REQ-1, REQ-3")}},
		{"several sentences over two lines", false, one("The CLI checks drafts.\nIt also pushes them."), []string{fmt.Sprintf(packed, "REQ-1")}},
		{"a sentence that starts with code", false, one("The CLI checks drafts. `plan push` sends them."), []string{fmt.Sprintf(packed, "REQ-1")}},
		{"a sentence that ends in emphasis", false, one("**The CLI checks drafts.** It also pushes them."), []string{fmt.Sprintf(packed, "REQ-1")}},
		{"dotted names and versions", false, one("The CLI reads v1.2 of plan.yaml and AC-1.1 at 3.5 seconds."), nil},
		{"abbreviations", false, one("The CLI checks each draft, e.g. a decision, a design, etc. before it is pushed."), nil},
		{"a sentence that ends in no", false, one("The CLI stops when the answer is no. It keeps the draft."), []string{fmt.Sprintf(packed, "REQ-1")}},
		{"marks inside code", false, one("The CLI prints `Done. Next?` after ``a ! b`` in each run."), nil},
		{"a question inside quotation marks", false, one("The CLI asks \"Push now?\" before it sends a draft."), nil},
		{"a numbered list", false, one("The CLI does this work:\n\n1. check the draft\n2. push the draft"), nil},
		{"IDs out of order", false, []entry{{"REQ-1", "One.", true}, {"REQ-3", "Three.", true}, {"REQ-2", "Two.", true}}, []string{fmt.Sprintf(order, "REQ-2", "REQ-3")}},
		{"IDs with a gap", false, []entry{{"REQ-2", "Two.", true}, {"REQ-10", "Ten.", true}}, nil},
		{"a new requirement with no criteria", false, []entry{{"REQ-1", "One.", false}, {"REQ-2", "Two.", false}}, []string{noneYet}},
		{"a new requirement with one bare statement", false, []entry{{"REQ-1", "One.", true}, {"REQ-2", "Two.", false}}, []string{fmt.Sprintf(someLack, "REQ-2")}},
		{"a revision with no criteria", true, []entry{{"REQ-1", "One.", false}, {"REQ-2", "Two.", false}}, nil},
		{"a revision with packed, unordered statements", true, []entry{{"REQ-2", "Two. Three.", false}, {"REQ-1", "One.", false}}, []string{fmt.Sprintf(order, "REQ-1", "REQ-2"), fmt.Sprintf(packed, "REQ-2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statements []core.RequirementStatement
			for _, e := range tc.entries {
				statement := core.RequirementStatement{ID: e.id, Statement: e.statement}
				if e.criterion {
					number := strings.TrimPrefix(e.id, "REQ-")
					statement.AcceptanceCriteria = []core.AcceptanceCriterion{{ID: "AC-" + number + ".1", Statement: "The CLI shall do it."}}
				}
				statements = append(statements, statement)
			}
			block, err := yaml.Marshal(statements)
			if err != nil {
				t.Fatal(err)
			}
			content := "# Demo capability\n\n```conveyor:requirements\n" + string(block) + "```\n"
			root := filepath.Join(t.TempDir(), "draft")
			front := "---\nmode: create\n---\n"
			if tc.revise {
				front = "---\nmode: revise\nbase_version: 1\n---\n"
				writePlanFile(t, root, "requirements/req-demo"+planBaseSuffix, content)
			}
			writePlanFile(t, root, "requirements/req-demo.md", front+content)
			out, err := runPlanCommand(t, "check", root)
			if err != nil {
				t.Fatalf("a structure warning failed the check: %v\n%s", err, out)
			}
			var got []string
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "warning: ") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("warnings:\n got %q\nwant %q\n%s", got, tc.want, out)
			}
		})
	}
}

func TestShortDocStrayCitations(t *testing.T) {
	t.Run("warns on inline REQ, AC, and DEC outside Links", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		design := "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" +
			"Follows REQ-1 and AC-1.1 under DEC-42.\n\n" +
			"Links: req-demo REQ-1, draft:dec/use-cli.\n\n" +
			"```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
		writePlanFile(t, draft, "system-designs/feature-demo.md", design)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("stray citation failed check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warning: feature-demo: short-docs: inline citation(s) outside Links: AC-1.1, DEC-42, REQ-1") {
			t.Fatalf("missing stray citation warning:\n%s", out)
		}
	})

	t.Run("allows citations inside Links section and fenced blocks", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		design := "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" +
			"Keeps drafts local.\n\n" +
			"```text\nExample: REQ-9 AC-9.1 DEC-99\n```\n\n" +
			"## Links\n\n- req-demo REQ-1, AC-1.1, DEC-42, draft:dec/use-cli.\n\n" +
			"```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
		writePlanFile(t, draft, "system-designs/feature-demo.md", design)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("Links section failed check: %v\n%s", err, out)
		}
		if strings.Contains(out, "inline citation(s) outside Links") {
			t.Fatalf("unexpected stray citation warning:\n%s", out)
		}
	})
}

func TestShortDocKitPins(t *testing.T) {
	const validManifest = `schema_version: 1
kits:
  - id: demo-kit
    name: Demo kit
    version: "1.0.0"
    path: kits/demo
    governing_pins:
      requirements:
        - document_id: req-demo
          version: 1
      system_designs: []
    exercises:
      - id: ex-check
        stages: [verify]
        kind: script
        argv: ["echo", "ok"]
        cwd: .
        timeout_seconds: 10
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: [ok]
        retry_policy: safe_to_replay
        safety_basis: read-only check
        operations: []
        evidence_outputs: []
        supports:
          - document_id: req-demo
            version: 1
            acceptance_criterion_id: AC-1.1
          - document_id: req-demo
            version: 1
            acceptance_criterion_id: AC-1.2
`
	t.Run("warns when draft requirement drops kit-pinned AC", func(t *testing.T) {
		repo, draft := newPlanRepo(t, true)
		writePlanFile(t, repo, ".conveyor/kits/manifest.yaml", validManifest)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("dropped kit-pinned AC failed check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warning: req-demo: short-docs: drops kit-pinned acceptance criterion AC-1.2 (pinned by kit: demo-kit)") {
			t.Fatalf("missing dropped AC warning:\n%s", out)
		}
		if strings.Contains(out, "drops kit-pinned acceptance criterion AC-1.1") {
			t.Fatalf("present AC-1.1 should not warn:\n%s", out)
		}
	})

	t.Run("skips silently when manifest is missing", func(t *testing.T) {
		_, draft := newPlanRepo(t, true)
		out, err := runPlanCommand(t, "check", draft)
		if err != nil || strings.Contains(out, "short-docs") {
			t.Fatalf("missing manifest: err=%v out=%q", err, out)
		}
	})

	t.Run("warns once without failing when manifest is malformed", func(t *testing.T) {
		repo, draft := newPlanRepo(t, true)
		writePlanFile(t, repo, ".conveyor/kits/manifest.yaml", "schema_version: [not-valid\n")
		out, err := runPlanCommand(t, "check", draft)
		if err != nil {
			t.Fatalf("malformed manifest failed check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warning: draft: short-docs: cannot parse .conveyor/kits/manifest.yaml") {
			t.Fatalf("missing malformed manifest warning:\n%s", out)
		}
	})
}

func TestShortDocTaskLength(t *testing.T) {
	const (
		header = "---\nrepo: conveyor\nrequirement_ids: [req-demo]\nsystem_design_ids: [feature-demo]\n---\n"
		lead   = "Implement req-demo AC-1.1 as feature-demo describes, following draft:dec/use-cli. " // 8 words
		prefix = "warning: draft:task/build: short-docs: "
		detail = prefix + "The task description holds implementation detail, such as a file path, a route list or a code value. Move it to the execution plan."
		long26 = prefix + "1 sentence is longer than 25 words. The longest has 26."
	)
	words := func(count int) string {
		return prefix + "The task description has " + strconv.Itoa(count) + " words. The limit is 200."
	}
	short := func(sentences int) string { return strings.Repeat("Short task detail stays readable. ", sentences) }
	long := strings.TrimSpace(strings.Repeat("word ", 26))
	_, draft := newPlanRepo(t, true)
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"200 words", lead + short(38) + "End now.", nil},
		{"201 words", lead + short(38) + "End right now.", []string{words(201)}},
		{"words after a block on a list item line", lead + "\n\n- ~~~text\n  code\n  ~~~\n\n" + short(82), []string{words(420)}},
		// The nested backtick lines keep the words inside the block: a tilde
		// block closes only on tildes. A block's words count like any others.
		{"words inside a block on a list item line", lead + "\n\n- ~~~text\n  ```text\n  " + short(82) + "\n  ```\n  ~~~\n", []string{words(420)}},
		{"long sentence", lead + long + ".", []string{long26}},
		{"long sentence inside a block on a list item line", lead + "\n\n- ```\n  " + long + ".\n  ```\n", nil},
		{"detail", lead + "\n\nSee docs/tasks.md first.", []string{detail}},
		{"all three", lead + short(38) + long + ". See docs/tasks.md first.", []string{words(227), long26, detail}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writePlanFile(t, draft, "tasks/build.md", header+tc.body+"\n")
			out, err := runPlanCommand(t, "check", draft)
			var got []string
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "short-docs") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("short-docs lines:\n got %q\nwant %q", got, tc.want)
			}
			if err != nil {
				t.Errorf("a warning failed the check: %v\n%s", err, out)
			}
		})
	}
}

// The task rule reads code blocks, file paths, and checklists. Requirements,
// designs, and decisions keep their own exact sentences, and none of the task
// additions reach them.
func TestShortDocDocumentParity(t *testing.T) {
	const (
		api      = "possible excluded detail: API endpoint or RPC list belongs in code/contracts rather than short docs"
		schema   = "possible excluded detail: table or column schema belongs in migrations/code rather than short docs"
		constant = "possible excluded detail: code-level constant or threshold assignment belongs in code rather than short docs"
		step     = "possible excluded detail: implementation step citing source files or functions belongs in task plans rather than short docs"

		loud  = "GET /v1/a\nPOST /v1/b\n\nCREATE TABLE tasks (id TEXT);\n\nMAX_RETRY_COUNT = 5\n\nEdit main.go to wire it.\n"
		quiet = "```text\n" + loud + "```\n\nSee docs/tasks.md and app.go:42.\n\n- [ ] One.\n- [x] Two.\n"
	)
	indent := func(text string) string {
		return "  " + strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n  ") + "\n"
	}
	for _, document := range []struct {
		id, file string
		text     func(prose string) string
	}{
		{"req-demo", "requirements/req-demo.md", func(prose string) string {
			return strings.Replace(planFixtureRequirement, "```conveyor:requirements", prose+"\n```conveyor:requirements", 1)
		}},
		{"feature-demo", "system-designs/feature-demo.md", func(prose string) string {
			return "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" + prose +
				"\nLinks: req-demo REQ-1, draft:dec/use-cli.\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
		}},
		{"draft:dec/use-cli", "decisions/use-cli.yaml", func(prose string) string {
			return "statement: Drafts are pushed by the CLI for req-demo REQ-1.\ncontext: |\n" + indent(prose) + "alternatives_rejected: None.\n"
		}},
	} {
		t.Run(document.id, func(t *testing.T) {
			_, draft := newPlanRepo(t, true)
			for _, tc := range []struct {
				prose string
				want  []string
			}{
				{loud, []string{api, schema, constant, step}},
				{quiet, nil},
			} {
				writePlanFile(t, draft, document.file, document.text(tc.prose))
				out, err := runPlanCommand(t, "check", draft)
				if err != nil {
					t.Fatalf("a warning failed the check: %v\n%s", err, out)
				}
				var got, want []string
				for _, line := range strings.Split(out, "\n") {
					if strings.Contains(line, "short-docs") {
						got = append(got, line)
					}
				}
				for _, sentence := range tc.want {
					want = append(want, "warning: "+document.id+": short-docs: "+sentence)
				}
				if !slices.Equal(got, want) {
					t.Errorf("short-docs lines:\n got %q\nwant %q", got, want)
				}
			}
		})
	}
}

// A decision item can state the requirements and code paths it governs. Check
// judges them by the factory's own rules, keeps a stated empty list apart from
// an omitted field, and still applies the citation and supersession checks.
func TestPlanCheckDecisionLinks(t *testing.T) {
	const item = "draft:dec/use-cli: "
	const shape = item + "LP-2: decisions/use-cli.yaml: decision YAML: "
	for _, tc := range []struct {
		name, links, prefix, reason string
	}{
		{"requirement only", "requirement_ids: [req-demo]\n", "", ""},
		{"path only", "governs:\n  - repository: conveyor\n    paths: [cmd/conveyor/**]\n", "", ""},
		{"combined with repeats and any order", "requirement_ids: [' req-b ', req-demo, req-b]\ngoverns:\n  - repository: conveyor\n    paths: [internal/**, cmd/*.go, internal/**]\n  - repository: conveyor\n    paths: [docs/**]\n", "", ""},
		{"malformed requirement ID", "requirement_ids: [\"req demo\"]\n", item + "LP-3: ", `decision requirement id "req demo" is not a requirement document id`},
		{"repository with a slash", "governs:\n  - repository: org/conveyor\n    paths: [cmd/**]\n", item + "LP-3: ", "governed repository must be a configured repository name"},
		{"no repository", "governs:\n  - paths: [cmd/**]\n", item + "LP-3: ", "governed repository must be a configured repository name"},
		{"empty paths", "governs:\n  - repository: conveyor\n    paths: []\n", item + "LP-3: ", `governed repository "conveyor" must name at least one path`},
		{"traversal", "governs:\n  - repository: conveyor\n    paths: [cmd/../../secret]\n", item + "LP-3: ", `governed path "cmd/../../secret" must be repository-relative`},
		{"absolute path", "governs:\n  - repository: conveyor\n    paths: [/etc/**]\n", item + "LP-3: ", `governed path "/etc/**" must be repository-relative`},
		{"character class glob", "governs:\n  - repository: conveyor\n    paths: [\"cmd/[ab]\"]\n", item + "LP-3: ", `governed path glob "cmd/[ab]" uses unsupported character-class syntax`},
		{"stated empty requirement list", "requirement_ids: []\n", item + "LP-3: ", "a decision must name at least one requirement or code path that it governs"},
		{"stated empty governs list", "governs: []\n", item + "LP-3: ", "a decision must name at least one requirement or code path that it governs"},
		{"links a draft design", "requirement_ids: [feature-demo]\n", item + "LP-3: ", "requirement_ids names feature-demo, which is a system-designs item of this draft, not a requirement"},
		{"null requirement list", "requirement_ids:\n", shape, "requirement_ids must be a list of requirement document IDs"},
		{"scalar requirement list", "requirement_ids: req-demo\n", shape, "requirement_ids must be a list of requirement document IDs"},
		{"nested requirement entry", "requirement_ids: [{id: req-demo}]\n", shape, "each requirement_ids entry must be one requirement document ID"},
		{"null governs", "governs:\n", shape, "governs must be a list of entries with repository and paths"},
		{"governs entry not a mapping", "governs: [conveyor]\n", shape, "governs entry 1 must be a mapping with repository and paths"},
		{"unknown governs field", "governs:\n  - repo: conveyor\n    paths: [cmd/**]\n", shape, `governs entry 1 has unknown field "repo"; use repository and paths`},
		{"repeated governs field", "governs:\n  - repository: conveyor\n    repository: other\n    paths: [cmd/**]\n", shape, "governs entry 1 states repository twice"},
		{"scalar paths", "governs:\n  - repository: conveyor\n    paths: cmd/**\n", shape, "governs entry 1: paths must be a list of path globs"},
		{"nested path", "governs:\n  - repository: conveyor\n    paths: [[cmd]]\n", shape, "governs entry 1: each path must be one path glob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "decisions/use-cli.yaml", planFixtureDecision+tc.links)
			if tc.prefix == "" {
				lines, err := checkPlanLines(t, root)
				if err != nil || len(planLinesWith(lines, item)) > 0 {
					t.Fatalf("check = %v\n%s", err, strings.Join(lines, "\n"))
				}
				return
			}
			lines := expectPlanFailure(t, root, tc.prefix+tc.reason)
			if got := planLinesWith(lines, item); len(got) != 1 {
				t.Fatalf("want one failure for the item, got %q", got)
			}
		})
	}

	// An omitted field reads as nil and a stated empty list does not.
	root := newPlanFixture(t)
	writePlanFile(t, root, "decisions/listed.yaml", planFixtureDecision+"requirement_ids: []\ngoverns: []\n")
	draft := readPlanFixture(t, root)
	if fields := draft.Item("draft:dec/use-cli")[0].Decision; fields.RequirementIDs != nil || fields.Governs != nil || fields.linked() {
		t.Fatalf("omitted links read as %+v", fields)
	}
	if fields := draft.Item("draft:dec/listed")[0].Decision; fields.RequirementIDs == nil || fields.Governs == nil || !fields.linked() {
		t.Fatalf("stated empty links read as %+v", fields)
	}

	// Each item reports its own failures, and a linked item still gets the
	// citation and supersession checks.
	root = newPlanFixture(t)
	writePlanFile(t, root, "decisions/use-cli.yaml", "statement: x\ncontext: y\nalternatives_rejected: z\nsupersedes: [DEC-1]\nrequirement_ids: [req-demo]\n")
	writePlanFile(t, root, "decisions/other.yaml", planFixtureDecision+"governs:\n  - repository: conveyor\n    paths: [../x]\n")
	writePlanFile(t, root, "decisions/third.yaml", planFixtureDecision+"requirement_ids: [\"bad id\"]\n")
	lines := expectPlanFailure(t, root, item+"AC-1.5:")
	for _, want := range []string{item + "AC-1.12:", "draft:dec/other: LP-3: governed path \"../x\" must be repository-relative", "draft:dec/third: LP-3: decision requirement id \"bad id\""} {
		if len(planLinesWith(lines, want)) != 1 {
			t.Fatalf("missing %q in %q", want, lines)
		}
	}
}
