package github

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestMergeBaseReadsOnlyACompleteAnswer(t *testing.T) {
	base, head, found := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	for _, c := range []struct{ name, base, body, want string }{
		{"diverged", base, `{"base_commit":{"sha":"` + base + `"},"merge_base_commit":{"sha":"` + found + `"}}`, found},
		{"other base", base, `{"base_commit":{"sha":"` + head + `"},"merge_base_commit":{"sha":"` + found + `"}}`, ""},
		{"no merge base", base, `{"base_commit":{"sha":"` + base + `"}}`, ""},
		{"not JSON", base, `<html>`, ""},
		{"branch name", "main", `{}`, ""},
	} {
		got, err := mergeBase(context.Background(), "org/app", c.base, head, func(_ context.Context, args ...string) ([]byte, error) {
			if want := "repos/org/app/compare/" + base + "..." + head + "?per_page=1&page=1"; args[1] != want {
				t.Errorf("%s asks for %s", c.name, args[1])
			}
			return []byte(c.body), nil
		})
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
}

func TestTouchedPathsNamesBothEndsOfARename(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	read := func(body string) ([]string, error) {
		return touchedPaths(context.Background(), "org/app", base, head, func(context.Context, ...string) ([]byte, error) { return []byte(body), nil })
	}
	got, err := read(`{"files":[{"filename":"new.sh","previous_filename":"old.sh"},{"filename":"a.go"}]}`)
	if err != nil || !slices.Equal(got, []string{"new.sh", "old.sh", "a.go"}) {
		t.Fatal(got, err)
	}
	full := `{"files":[` + strings.TrimSuffix(strings.Repeat(`{"filename":"a"},`, compareFileLimit), ",") + `]}`
	for _, body := range []string{full, `{}`, `{"files":[{}]}`, `x`} {
		if got, err := read(body); err == nil {
			t.Errorf("%.30s reads as %d paths", body, len(got))
		}
	}
}
