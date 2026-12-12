package store

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The generated crate branch follows the slug rule of component-crates
// invariant 43: trim, lowercase ASCII, keep a-z and 0-9, collapse other runs
// to one hyphen, trim outer hyphens, cap at 60, trim a trailing hyphen the
// cap leaves, and fall back to the crate ID without crate- (req-crates
// AC-7.5; DEC-164(2)).
func TestAutoCrateBranchSlugAndBase(t *testing.T) {
	const id = "crate-261212-a1b2c3"
	for _, test := range []struct {
		name, input, slug, base string
	}{
		{"plain", "Spring release", "spring-release", "crate/spring-release"},
		{"trimmed", "  Spring release  ", "spring-release", "crate/spring-release"},
		{"uppercase and digits", "Billing V2 Q3", "billing-v2-q3", "crate/billing-v2-q3"},
		{"punctuation run", "Billing -- v2!!! (Q3)", "billing-v2-q3", "crate/billing-v2-q3"},
		{"outer punctuation", "--[Wave]--", "wave", "crate/wave"},
		{"slash and dot", "feature/wave.2", "feature-wave-2", "crate/feature-wave-2"},
		{"underscore", "snake_case_name", "snake-case-name", "crate/snake-case-name"},
		{"non-ASCII letters", "Café Ünïon", "caf-n-on", "crate/caf-n-on"},
		{"exactly 60", strings.Repeat("a", 60), strings.Repeat("a", 60), "crate/" + strings.Repeat("a", 60)},
		{"cut at 60", strings.Repeat("ab", 40), strings.Repeat("ab", 30), "crate/" + strings.Repeat("ab", 30)},
		{"cut leaves a hyphen", strings.Repeat("a", 59) + " bcd", strings.Repeat("a", 59), "crate/" + strings.Repeat("a", 59)},
		{"empty", "", "", "crate/261212-a1b2c3"},
		{"only spaces", "   ", "", "crate/261212-a1b2c3"},
		{"only punctuation", "!!! ???", "", "crate/261212-a1b2c3"},
		{"only non-ASCII", "日本語", "", "crate/261212-a1b2c3"},
	} {
		if got := AutoCrateBranchSlug(test.input); got != test.slug {
			t.Errorf("%s: slug(%q) = %q, want %q", test.name, test.input, got, test.slug)
		}
		if got := AutoCrateBranchBase(test.input, id); got != test.base {
			t.Errorf("%s: base(%q) = %q, want %q", test.name, test.input, got, test.base)
		}
	}
}

// Candidates are base, base-2, base-3, never cumulative suffixes, and the
// resolved branch skips every taken crate branch and base branch.
func TestResolveAutoCrateBranch(t *testing.T) {
	const id = "crate-261212-a1b2c3"
	for _, test := range []struct {
		name         string
		crateName    string
		taken, bases []string
		want         string
	}{
		{"free", "Wave", nil, nil, "crate/wave"},
		{"crate collision", "Wave", []string{"crate/wave"}, nil, "crate/wave-2"},
		{"suffix chain", "Wave", []string{"crate/wave", "crate/wave-2", "crate/wave-3"}, nil, "crate/wave-4"},
		{"gap in the chain", "Wave", []string{"crate/wave", "crate/wave-3"}, nil, "crate/wave-2"},
		{"base collision", "Wave", nil, []string{"main", "crate/wave"}, "crate/wave-2"},
		{"crate and base", "Wave", []string{"crate/wave"}, []string{"crate/wave-2"}, "crate/wave-3"},
		{"unrelated branches", "Wave", []string{"crate/wave-x", "feature/wave"}, []string{"main"}, "crate/wave"},
		{"suffix after the cap", strings.Repeat("a", 70), []string{"crate/" + strings.Repeat("a", 60)}, nil, "crate/" + strings.Repeat("a", 60) + "-2"},
		{"fallback collision", "!!!", []string{"crate/261212-a1b2c3"}, nil, "crate/261212-a1b2c3-2"},
	} {
		got, err := ResolveAutoCrateBranch(test.crateName, id, test.taken, test.bases)
		if err != nil {
			t.Fatalf("%s: err = %v", test.name, err)
		}
		if got == nil || *got != test.want {
			t.Fatalf("%s: branch = %v, want %s", test.name, got, test.want)
		}
	}
	for attempt, want := range map[int]string{0: "crate/wave", 1: "crate/wave", 2: "crate/wave-2", 10: "crate/wave-10"} {
		if got := AutoCrateBranchCandidate("crate/wave", attempt); got != want {
			t.Errorf("candidate %d = %q, want %q", attempt, got, want)
		}
	}
}

// A resolved branch passes NormalizeCrateBranch, so an illegal candidate is
// refused as a branch field error and never stored.
func TestResolveAutoCrateBranchValidatesTheResult(t *testing.T) {
	got, err := ResolveAutoCrateBranch("Wave", "crate-261212-a1b2c3", nil, nil)
	if err != nil || got == nil {
		t.Fatalf("branch = %v, err = %v", got, err)
	}
	if _, err := NormalizeCrateBranch(got); err != nil {
		t.Fatalf("resolved branch %q is not a legal branch: %v", *got, err)
	}
	// A crate ID ending in .lock makes an illegal fallback name.
	if _, err := ResolveAutoCrateBranch("", "crate-x.lock", nil, nil); err == nil {
		t.Fatal("illegal fallback branch accepted")
	} else {
		var field *CrateFieldError
		if !errors.As(err, &field) || field.Field != "branch" {
			t.Fatalf("err = %v, want a branch field error", err)
		}
	}
}

func TestCrateBaseRetarget(t *testing.T) {
	previous := "feature/wave"
	repoBases := map[string]string{"conveyor": "main"}
	open := core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "main", State: core.TaskQueued}
	for _, test := range []struct {
		name      string
		task      core.Task
		previous  *string
		newBranch string
		bases     map[string]string
		onJoin    bool
		want      string
		ok        bool
	}{
		{name: "edit repo base", task: open, previous: &previous, newBranch: "feature/other", bases: repoBases, want: "feature/other", ok: true},
		{name: "edit previous crate branch", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "feature/wave", State: core.TaskQueued}, previous: &previous, newBranch: "feature/other", bases: repoBases, want: "feature/other", ok: true},
		{name: "edit other base", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "develop", State: core.TaskQueued}, previous: &previous, newBranch: "feature/other", bases: repoBases},
		{name: "edit merged", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "main", State: core.TaskMerged}, previous: &previous, newBranch: "feature/other", bases: repoBases},
		{name: "edit closed", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "main", State: core.TaskClosed}, previous: &previous, newBranch: "feature/other", bases: repoBases},
		{name: "join repo base", task: open, previous: &previous, newBranch: "feature/wave", bases: repoBases, onJoin: true, want: "feature/wave", ok: true},
		{name: "join previous crate branch", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "feature/wave", State: core.TaskQueued}, previous: &previous, newBranch: "feature/other", bases: repoBases, onJoin: true},
		{name: "join other base", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "develop", State: core.TaskQueued}, previous: &previous, newBranch: "feature/wave", bases: repoBases, onJoin: true},
		{name: "missing repo edit previous", task: core.Task{ID: "t1", Repo: "other", BaseBranch: "feature/wave", State: core.TaskQueued}, previous: &previous, newBranch: "feature/other", bases: repoBases, want: "feature/other", ok: true},
		{name: "missing repo join", task: core.Task{ID: "t1", Repo: "other", BaseBranch: "main", State: core.TaskQueued}, previous: &previous, newBranch: "feature/wave", bases: repoBases, onJoin: true},
		{name: "nil bases edit previous", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "feature/wave", State: core.TaskQueued}, previous: &previous, newBranch: "feature/other", want: "feature/other", ok: true},
		{name: "empty new branch", task: open, previous: &previous, bases: repoBases},
		{name: "already on new branch", task: core.Task{ID: "t1", Repo: "conveyor", BaseBranch: "feature/other", State: core.TaskQueued}, previous: &previous, newBranch: "feature/other", bases: repoBases},
	} {
		got, ok := CrateBaseRetarget(test.task, test.previous, test.newBranch, test.bases, test.onJoin)
		if got != test.want || ok != test.ok {
			t.Errorf("%s: got (%q, %t), want (%q, %t)", test.name, got, ok, test.want, test.ok)
		}
	}
}

func TestChildFirstOrder(t *testing.T) {
	for _, test := range []struct {
		name     string
		ids      []string
		parentOf map[string]string
		want     []string
	}{
		{name: "empty"},
		{name: "no parents sorts by id", ids: []string{"b", "a"}, parentOf: map[string]string{}, want: []string{"a", "b"}},
		{name: "child before parent even when parent id is smaller", ids: []string{"child", "parent"}, parentOf: map[string]string{"child": "parent"}, want: []string{"child", "parent"}},
		{name: "deeper child first", ids: []string{"parent", "child", "grand"}, parentOf: map[string]string{"child": "parent", "grand": "child"}, want: []string{"grand", "child", "parent"}},
		{name: "ancestor outside ids still counts", ids: []string{"uncle", "child"}, parentOf: map[string]string{"child": "mid", "mid": "root", "uncle": "root"}, want: []string{"child", "uncle"}},
		{name: "equal depth sorts by id", ids: []string{"b", "a"}, parentOf: map[string]string{"a": "root", "b": "root"}, want: []string{"a", "b"}},
		{name: "cycle does not loop", ids: []string{"a"}, parentOf: map[string]string{"a": "a"}, want: []string{"a"}},
		{name: "nil parent map sorts by id", ids: []string{"b", "a"}, want: []string{"a", "b"}},
	} {
		got := ChildFirstOrder(test.ids, test.parentOf)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
		if len(test.ids) > 0 && slices.Equal(got, test.ids) && !slices.Equal(test.ids, test.want) {
			t.Errorf("%s: reordered in place", test.name)
		}
	}
}
