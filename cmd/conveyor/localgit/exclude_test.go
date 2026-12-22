package localgit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func excludeFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"config", "user.email", "t@example.test"}, {"config", "user.name", "t"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

func readExclude(t *testing.T, primary string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(primary, ".git", "info", "exclude"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestEnsureExcludedAppendsOnceAndNeverDuplicates(t *testing.T) {
	primary := excludeFixture(t)
	ctx := context.Background()
	appended, err := EnsureExcluded(ctx, primary, "_worktrees")
	if err != nil || !appended {
		t.Fatalf("first EnsureExcluded = %v, %v", appended, err)
	}
	appended, err = EnsureExcluded(ctx, primary, "_worktrees")
	if err != nil || appended {
		t.Fatalf("second EnsureExcluded = %v, %v; want no append", appended, err)
	}
	if count := strings.Count(readExclude(t, primary), "_worktrees/\n"); count != 1 {
		t.Fatalf("exclude entry count = %d in %q", count, readExclude(t, primary))
	}
}

// Another ignore rule can hide the directory, but only the local entry keeps it
// hidden when that rule changes (DEC-284).
func TestEnsureExcludedAddsTheLocalEntryWhenGitignoreHidesTheDirectory(t *testing.T) {
	primary := excludeFixture(t)
	if err := os.WriteFile(filepath.Join(primary, ".gitignore"), []byte("_worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		appended, err := EnsureExcluded(context.Background(), primary, "_worktrees")
		if err != nil || appended != want {
			t.Fatalf("EnsureExcluded call %d = %v, %v; want %v", i+1, appended, err, want)
		}
		if count := strings.Count(readExclude(t, primary), "_worktrees/\n"); count != 1 {
			t.Fatalf("local entry count after call %d = %d in %q", i+1, count, readExclude(t, primary))
		}
	}
	if data, err := os.ReadFile(filepath.Join(primary, ".gitignore")); err != nil || string(data) != "_worktrees/\n" {
		t.Fatalf(".gitignore changed: %q, %v", data, err)
	}
}

func TestEnsureExcludedRefusesATrackedDirectory(t *testing.T) {
	primary := excludeFixture(t)
	if err := os.MkdirAll(filepath.Join(primary, "_worktrees"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "_worktrees", "tracked.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "add", "_worktrees/tracked.txt")
	cmd.Dir = primary
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	_, err := EnsureExcluded(context.Background(), primary, "_worktrees")
	if err == nil || !strings.Contains(err.Error(), "holds tracked files") {
		t.Fatalf("EnsureExcluded error = %v", err)
	}
	if strings.Contains(readExclude(t, primary), "_worktrees") {
		t.Fatalf("exclude edited for a tracked dir: %q", readExclude(t, primary))
	}
}

func TestLocalExcludeCoversOnlyLiteralFolderEntries(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, exclude, folder string
		want                  bool
	}{
		{"trailing slash", "a/b/\n", "a/b", true},
		{"both slashes", "/a/b/\n", "a/b", true},
		{"no slash", "a/b\n", "a/b", true},
		{"leading slash", "/a/b\n", "a/b", true},
		{"CRLF", "x\r\na/b/\r\n", "a/b", true},
		{"no final newline", "x\na/b/", "a/b", true},
		{"parent folder", "a/\n", "a/b", true},
		{"deeper folder", "a/b/c/\n", "a/b", false},
		{"sibling folder", "a/c/\n", "a/b", false},
		{"partial name", "a/bb/\na/\n", "aa/b", false},
		{"name prefix", "a/b/\n", "a/bb", false},
		{"other depth", "b/\n", "a/b", false},
		{"blank lines", "\n/\n//\n", "a/b", false},
		{"two leading slashes", "//a/b/\n", "a/b", false},
		{"two trailing slashes", "a/b//\n", "a/b", false},
		{"comment", "#a/b/\n", "a/b", false},
		{"negation", "!a/b/\n", "a/b", false},
		{"star", "a/*\n", "a/b", false},
		{"question mark", "a/?\n", "a/b", false},
		{"class", "a/[b]/\n", "a/b", false},
		{"escape", "a/\\b/\n", "a/b", false},
		{"empty file", "", "a/b", false},
	} {
		primary := excludeFixture(t)
		if err := os.WriteFile(filepath.Join(primary, ".git", "info", "exclude"), []byte(test.exclude), 0o644); err != nil {
			t.Fatal(err)
		}
		exclude, err := ReadLocalExclude(ctx, primary)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if got := exclude.Covers(test.folder); got != test.want {
			t.Errorf("%s: exclude %q covers %s = %v, want %v", test.name, test.exclude, test.folder, got, test.want)
		}
		if test.want {
			check := exec.Command("git", "check-ignore", "-q", "--", test.folder+"/")
			check.Dir = primary
			if err := check.Run(); err != nil {
				t.Errorf("%s: Git does not read %q as an entry for %s: %v", test.name, test.exclude, test.folder, err)
			}
		}
	}
}

func TestReadLocalExcludeReadsMissingAsEmptyAndStopsOnOtherErrors(t *testing.T) {
	ctx := context.Background()
	primary := excludeFixture(t)
	excludePath := filepath.Join(primary, ".git", "info", "exclude")
	if err := os.RemoveAll(excludePath); err != nil {
		t.Fatal(err)
	}
	if exclude, err := ReadLocalExclude(ctx, primary); err != nil || exclude.Covers("_worktrees") {
		t.Fatalf("missing file = %+v, %v; want no entry", exclude, err)
	}
	if err := os.Mkdir(excludePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLocalExclude(ctx, primary); err == nil || !strings.Contains(err.Error(), "read "+excludePath) {
		t.Fatalf("unreadable file error = %v", err)
	}
	if appended, err := EnsureExcluded(ctx, primary, "_worktrees"); err == nil || appended {
		t.Fatalf("EnsureExcluded with an unreadable file = %v, %v", appended, err)
	}
}

func TestEnsureExcludedRefusesNonLiteralDirectories(t *testing.T) {
	primary := excludeFixture(t)
	for _, dir := range []string{"#trees", "!trees", "[trees]", "tr*es", "tr?es", ":(glob)trees", "tr\nees", "../trees", "-trees"} {
		if _, err := EnsureExcluded(context.Background(), primary, dir); err == nil || !strings.Contains(err.Error(), "literal path") {
			t.Fatalf("dir %q error = %v", dir, err)
		}
	}
	if exclude := readExclude(t, primary); strings.Contains(exclude, "trees") {
		t.Fatalf("exclude edited for a non-literal dir: %q", exclude)
	}
	if !LiteralGitPath("_worktrees") || !LiteralGitPath("nested/.trees") {
		t.Fatal("literal paths refused")
	}
}

func TestTrackedUnderReadsTheDirectoryLiterally(t *testing.T) {
	primary := excludeFixture(t)
	if err := os.MkdirAll(filepath.Join(primary, "tracked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "tracked", "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "add", "tracked/file")
	cmd.Dir = primary
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	// As a glob pathspec, "track*" would match tracked/file.
	if tracked, err := TrackedUnder(context.Background(), primary, "track*"); err != nil || tracked {
		t.Fatalf("TrackedUnder(track*) = %v, %v", tracked, err)
	}
	if tracked, err := TrackedUnder(context.Background(), primary, "tracked"); err != nil || !tracked {
		t.Fatalf("TrackedUnder(tracked) = %v, %v", tracked, err)
	}
}
