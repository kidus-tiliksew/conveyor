package governedpath

import "testing"

func TestOverlapFindsACommonPath(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want bool
	}{
		{"internal/core/**", "internal/core/decision*.go", true},
		{"internal/core/**", "internal/**/scope.go", true},
		{"internal/core/**", "internal/corex/**", false},
		{"internal/core/**", "internal/core", false},
		{"internal/*/a.go", "internal/core/*.go", true},
		{"internal/*/a.go", "internal/core/deep/a.go", false},
		{"internal/*/a.go", "**/a.go", true},
		{"**/a.go", "a.go", true},
		{"**/a.go", "b/**/c.go", false},
		{"web/**", "**/*.tsx", true},
		{"web/**", "**", true},
		{"a?c", "a/c", false},
		{"a?c", "a*", true},
		{"docs/é*", "docs/è*", false},
		{"docs/é*", "docs/**", true},
		{"x/**/y/**", "x/y", false},
		{"x/**/y/**", "x/z/y/w", true},
	} {
		if got := Overlap(test.a, test.b); got != test.want {
			t.Errorf("Overlap(%q, %q)=%t, want %t", test.a, test.b, got, test.want)
		}
		if got := Overlap(test.b, test.a); got != test.want {
			t.Errorf("Overlap(%q, %q)=%t, want %t", test.b, test.a, got, test.want)
		}
	}
}

// A glob without a wildcard names one path, so Overlap must agree with Match.
func TestOverlapAgreesWithMatch(t *testing.T) {
	globs := []string{"**", "**/a.go", "x/**", "x/*", "x/**/a.go", "*.go", "x/?.go", "**x/a.go", "x**/a.go"}
	paths := []string{"a.go", "x/a.go", "x/y/a.go", "x/y/z", "xx/a.go", "x", "y/x/a.go"}
	for _, glob := range globs {
		for _, path := range paths {
			if got, want := Overlap(glob, path), Match(glob, path); got != want {
				t.Errorf("Overlap(%q, %q)=%t, Match=%t", glob, path, got, want)
			}
		}
	}
}
