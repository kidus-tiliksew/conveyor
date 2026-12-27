package governedpath

import "testing"

func TestGlobMatchesLettersOfEveryLength(t *testing.T) {
	for _, test := range []struct {
		name, glob, path string
		want             bool
	}{
		{"one byte", "docs/e/**", "docs/e/plan.md", true},
		{"one byte, other folder", "docs/e/**", "docs/f/plan.md", false},
		{"one byte, special letters", "docs/a+b(c)/*.md", "docs/a+b(c)/plan.md", true},
		{"one byte, star stays in its folder", "docs/*.md", "docs/e/plan.md", false},
		{"one byte, question mark", "docs/?.md", "docs/e.md", true},
		{"two bytes", "docs/é/**", "docs/é/plan.md", true},
		{"two bytes, other letter", "docs/é/**", "docs/è/plan.md", false},
		{"two bytes, not the letters of its single bytes", "docs/é/**", "docs/Ã©/plan.md", false},
		{"two bytes beside wildcards", "**/caf?-é*.md", "docs/café-été.md", true},
		{"three bytes", "docs/日本/*.md", "docs/日本/plan.md", true},
		{"three bytes, other letter", "docs/日本/*.md", "docs/日木/plan.md", false},
		{"four bytes", "docs/🚀/**", "docs/🚀/plan.md", true},
		{"four bytes, other letter", "docs/🚀/**", "docs/🚁/plan.md", false},
		{"four bytes, question mark is one letter", "docs/?/plan.md", "docs/🚀/plan.md", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateGlob(test.glob); err != nil {
				t.Fatalf("ValidateGlob(%q): %v", test.glob, err)
			}
			if got := Match(test.glob, test.path); got != test.want {
				t.Errorf("Match(%q, %q)=%t, want %t", test.glob, test.path, got, test.want)
			}
		})
	}
}
