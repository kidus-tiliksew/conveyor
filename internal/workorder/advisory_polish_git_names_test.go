package workorder

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// polishRepo is a throwaway repository, so that Git itself writes each diff.
type polishRepo struct {
	t   *testing.T
	dir string
}

func (r polishRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	// A setting on the test machine must not change how Git writes names.
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (r polishRepo) write(name, content string) {
	r.t.Helper()
	file := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// diff commits existing, applies change, and returns Git's diff between the two.
func (r polishRepo) diff(existing []string, change func(polishRepo)) string {
	r.t.Helper()
	r.git("init", "-q")
	r.write("README.md", "base\n")
	for _, name := range existing {
		r.write(name, "one\ntwo\nthree\n")
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "base")
	change(r)
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "polish")
	return r.git("diff", "-M", "HEAD~1", "HEAD")
}

func polishScopeVerdict(t *testing.T, diff string, cited ...string) (bool, string) {
	t.Helper()
	f := newPolishFixture(t, config.PolicyContract{
		MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
		AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
	})
	f.diffText = diff
	scope := map[string]struct{}{}
	for _, name := range cited {
		scope[name] = struct{}{}
	}
	return f.service.evaluateAdvisoryPolishScope(f.ctx, f.task, core.WorkOrder{BaselineSHA: strings.Repeat("b", 40)},
		"acme/app", strings.Repeat("a", 40), strings.Repeat("d", 40), nil, scope, nil)
}

func TestAdvisoryPolishScopeReadsNamesFromRealGit(t *testing.T) {
	rename := func(from, to string) func(polishRepo) {
		return func(r polishRepo) {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(r.dir, to)), 0o755); err != nil {
				r.t.Fatal(err)
			}
			r.git("mv", from, to)
		}
	}
	mode := func(name string) func(polishRepo) {
		return func(r polishRepo) {
			if err := os.Chmod(filepath.Join(r.dir, name), 0o755); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	add := func(name string) func(polishRepo) { return func(r polishRepo) { r.write(name, "") } }
	edit := func(name string) func(polishRepo) {
		return func(r polishRepo) { r.write(name, "one\nchanged\nthree\n") }
	}
	for _, test := range []struct {
		name     string
		existing []string
		change   func(polishRepo)
		// marker is text that shows Git wrote the kind of diff the row is about.
		marker string
		// inside names every changed file. Each entry of outside leaves one out.
		inside  []string
		outside [][]string
	}{
		{"accent, pure rename", []string{"docs/café.md"}, rename("docs/café.md", "docs/thé.md"),
			`rename from "docs/caf\303\251.md"`, []string{"docs/café.md", "docs/thé.md"},
			[][]string{{"docs/café.md"}, {"docs/thé.md"}}},
		{"accent on one side of a rename", []string{"docs/cafe.md"}, rename("docs/cafe.md", "docs/café.md"),
			`a/docs/cafe.md "b/docs/caf\303\251.md"`, []string{"docs/cafe.md", "docs/café.md"},
			[][]string{{"docs/cafe.md"}, {"docs/café.md"}}},
		{"accent lost in a rename", []string{"docs/café.md"}, rename("docs/café.md", "docs/cafe.md"),
			`"a/docs/caf\303\251.md" b/docs/cafe.md`, []string{"docs/cafe.md", "docs/café.md"},
			[][]string{{"docs/cafe.md"}, {"docs/café.md"}}},
		{"accent, mode change", []string{"docs/café.md"}, mode("docs/café.md"),
			"new mode 100755", []string{"docs/café.md"}, [][]string{{"docs/cafe.md"}}},
		{"accent, added empty file", nil, add("docs/café.md"),
			"new file mode 100644", []string{"docs/café.md"}, [][]string{{"docs/cafe.md"}}},
		{"accent, edit", []string{"docs/café.md"}, edit("docs/café.md"),
			`+++ "b/docs/caf\303\251.md"`, []string{"docs/café.md"}, [][]string{{"docs/cafe.md"}}},
		{"top-level folder b, edit", []string{"b/plan.md"}, edit("b/plan.md"),
			"+++ b/b/plan.md", []string{"b/plan.md"}, [][]string{{"plan.md"}}},
		{"top-level folder b, mode change", []string{"b/plan.md"}, mode("b/plan.md"),
			"new mode 100755", []string{"b/plan.md"}, [][]string{{"plan.md"}}},
		{"top-level folder b, rename", []string{"b/plan.md"}, rename("b/plan.md", "b/note.md"),
			"rename to b/note.md", []string{"b/plan.md", "b/note.md"}, [][]string{{"b/plan.md", "note.md"}, {"plan.md", "b/note.md"}}},
		{"spaces that look like a second name, rename", []string{"x b/one.md"}, rename("x b/one.md", "x b/two.md"),
			"rename from x b/one.md", []string{"x b/one.md", "x b/two.md"}, [][]string{{"x b/one.md"}, {"x b/two.md"}}},
		{"spaces that look like a second name, mode change", []string{"x b/one.md"}, mode("x b/one.md"),
			"new mode 100755", []string{"x b/one.md"}, [][]string{{"x"}}},
		{"spaces, edit", []string{"docs/my plan.md"}, edit("docs/my plan.md"),
			"+++ b/docs/my plan.md\t", []string{"docs/my plan.md"}, [][]string{{"docs/my"}}},
		{"spaces and an accent, edit", []string{"docs/my café.md"}, edit("docs/my café.md"),
			"+++ \"b/docs/my caf\\303\\251.md\"\t", []string{"docs/my café.md"}, [][]string{{"docs/my cafe.md"}}},
		{"plain, pure rename", []string{"docs/plan.md"}, rename("docs/plan.md", "docs/note.md"),
			"rename to docs/note.md", []string{"docs/plan.md", "docs/note.md"}, [][]string{{"docs/plan.md"}, {"docs/note.md"}}},
		{"plain, mode change", []string{"docs/plan.md"}, mode("docs/plan.md"),
			"new mode 100755", []string{"docs/plan.md"}, [][]string{{"docs/note.md"}}},
		{"plain, added empty file", nil, add("docs/plan.md"),
			"new file mode 100644", []string{"docs/plan.md"}, [][]string{{"docs/note.md"}}},
		{"plain, edit", []string{"docs/plan.md"}, edit("docs/plan.md"),
			"+++ b/docs/plan.md", []string{"docs/plan.md"}, [][]string{{"docs/note.md"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			diff := polishRepo{t, t.TempDir()}.diff(test.existing, test.change)
			if !strings.Contains(diff, test.marker) {
				t.Fatalf("Git wrote no %q in:\n%s", test.marker, diff)
			}
			if ok, reason := polishScopeVerdict(t, diff, test.inside...); !ok {
				t.Errorf("scope %q: refused with %q, want accepted\n%s", test.inside, reason, diff)
			}
			for _, scope := range test.outside {
				if ok, reason := polishScopeVerdict(t, diff, scope...); ok || reason != "out_of_scope_path" {
					t.Errorf("scope %q: accepted=%t reason=%q, want a review for out_of_scope_path\n%s", scope, ok, reason, diff)
				}
			}
		})
	}
}

// A file that the check cannot name can be any file, so it needs a reviewer.
func TestAdvisoryPolishScopeRefusesUnnamedFiles(t *testing.T) {
	const edit = "diff --git a/foo.md b/foo.md\n--- a/foo.md\n+++ b/foo.md\n@@ -1 +1 @@\n-a\n+b\n"
	const unnamed = "diff --git a/x b/y b/z\nold mode 100644\nnew mode 100755\n"
	if ok, reason := polishScopeVerdict(t, edit, "foo.md"); !ok {
		t.Fatalf("readable diff refused with %q", reason)
	}
	for _, test := range []struct{ name, diff string }{
		{"only section", unnamed},
		{"first section", unnamed + edit},
		{"last section", edit + unnamed},
		{"broken escape", edit + "diff --git \"a/caf\\3\" \"b/caf\\3\"\nold mode 100644\nnew mode 100755\n"},
		{"broken escape beside a readable name", "diff --git a/foo.md b/foo.md\nrename from \"caf\\3\"\nrename to foo.md\n"},
		{"name outside the repository", edit + "diff --git a/../x b/../x\nold mode 100644\nnew mode 100755\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if ok, reason := polishScopeVerdict(t, test.diff, "foo.md"); ok || reason != "diff_unreadable" {
				t.Errorf("accepted=%t reason=%q, want a review for diff_unreadable", ok, reason)
			}
		})
	}
}
