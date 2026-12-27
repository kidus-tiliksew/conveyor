package gitx

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The planning search promises Git's own answers, so real Git judges each row.
func TestSnapshotGrepMatchesRealGit(t *testing.T) {
	lines := []string{
		"echo $CONVEYOR_HOME", "echo CONVEYOR_HOME", "$X", "X", "a$X", "$(MAKE) test",
		"x^y", "xy", "^a", "^ab", "a", "ab", "ba", "b", "a$", "a$b", "a|b", "(^a)", `\(^a`,
		"d", "7", `\`, `a\b`, `\d`, `\\`, "]", "a]", `\]`, "docs/é", "docs/e",
	}
	dir := t.TempDir()
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		// A setting on the test machine must not choose another search syntax.
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C.UTF-8")
		out, err := cmd.Output()
		return string(out), err
	}
	if _, err := git("init", "-q"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lines.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git("add", "lines.txt"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, pattern string }{
		{"dollar before a name", `$X`},
		{"dollar before a long name", `$CONVEYOR_`},
		{"dollar before a Make variable", `$(MAKE)`},
		{"dollar in the middle", `a$b`},
		{"caret in the middle", `x^y`},
		{"second caret", `^^a`},
		{"caret at the start", `^a`},
		{"dollar at the end", `a$`},
		{"caret at the start of a group", `\(^a\)`},
		{"dollar at the end of a group", `\(a$\)`},
		{"anchors around an alternative", `b$\|^x`},
		{"caret after an escaped backslash and a parenthesis", `\\(^a`},
		{"escaped dollar and caret", `\^a\|\$X`},
		{"backslash and letter in a bracket", `[\d]`},
		{"backslash at the end of a bracket", `[^\]`},
		{"backslash after a named class", `[[:digit:]\d]`},
		{"dollar and caret in a bracket", `[$^]`},
		{"plain word", `CONVEYOR`},
		{"plain letters with an accent", `docs/é`},
		{"plain dot and star", `a.*b`},
	} {
		t.Run(test.name, func(t *testing.T) {
			out, err := git("grep", "-h", "-e", test.pattern, "--", "lines.txt")
			var exit *exec.ExitError
			if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
				t.Fatalf("git grep: %v", err)
			}
			want := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			// A pattern that finds nothing, or everything, compares nothing.
			if out == "" || len(want) == len(lines) {
				t.Fatalf("git grep %q found %d of %d lines, so the row proves nothing", test.pattern, len(want), len(lines))
			}
			match, err := snapshotGrepPattern(t.Context(), test.pattern, false)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, line := range lines {
				ok, err := match(line)
				if err != nil {
					t.Fatal(err)
				}
				if ok {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("pattern %q found %q, Git found %q", test.pattern, got, want)
			}
		})
	}
}
