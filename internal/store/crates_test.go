package store

import (
	"errors"
	"strings"
	"testing"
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
