package localgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LocalExclude holds the literal folder entries of one repository's own
// info/exclude file. Other ignore sources, such as a tracked .gitignore, never
// count: they can change with any commit (component-git-delivery; DEC-284).
type LocalExclude struct {
	path    string
	data    []byte
	folders map[string]bool
}

// ReadLocalExclude reads the info/exclude file that Git uses for the primary
// checkout. A missing file holds no entry. Any other read error is returned.
func ReadLocalExclude(ctx context.Context, primary string) (LocalExclude, error) {
	excludePath, err := commandOutput(ctx, primary, "git", "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if err != nil {
		return LocalExclude{}, err
	}
	exclude := LocalExclude{path: strings.TrimRight(excludePath, "\r\n"), folders: map[string]bool{}}
	exclude.data, err = os.ReadFile(exclude.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return LocalExclude{}, fmt.Errorf("read %s: %w", exclude.path, err)
	}
	for _, line := range strings.Split(string(exclude.data), "\n") {
		if folder, ok := literalExcludeFolder(strings.TrimSuffix(line, "\r")); ok {
			exclude.folders[folder] = true
		}
	}
	return exclude, nil
}

// literalExcludeFolder returns the folder that one exclude line names with a
// positive literal pattern. It allows one leading and one trailing slash.
// Blank lines, comments, negations, globs, and escapes name no folder.
func literalExcludeFolder(line string) (string, bool) {
	if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") || strings.ContainsAny(line, `*?[\`) {
		return "", false
	}
	folder := strings.TrimSuffix(strings.TrimPrefix(line, "/"), "/")
	if folder == "" || strings.HasPrefix(folder, "/") || strings.HasSuffix(folder, "/") {
		return "", false
	}
	return folder, true
}

// Covers reports whether an entry names folder or one of its parent folders.
// folder is a slash-separated path relative to the primary checkout.
func (e LocalExclude) Covers(folder string) bool {
	for {
		if e.folders[folder] {
			return true
		}
		cut := strings.LastIndexByte(folder, '/')
		if cut < 0 {
			return false
		}
		folder = folder[:cut]
	}
}

// EnsureExcluded gives an in-repository worktree container its local exclude
// entry before a worktree is created in it, so `git add -A` in the primary
// checkout cannot stage the nested worktree. It refuses a dir that holds
// tracked files and appends one "<dir>/" line to the repository's info/exclude
// unless an entry there already covers the dir, also when another ignore rule
// hides the dir. It never edits a tracked .gitignore (component-git-delivery;
// DEC-284). It reports whether it appended.
func EnsureExcluded(ctx context.Context, primary, dir string) (bool, error) {
	if !LiteralGitPath(dir) {
		return false, fmt.Errorf("in-repository worktree directory %q must use only ASCII letters, digits, '.', '_', and '-' in each path component, so Git reads it as a literal path", dir)
	}
	tracked, err := TrackedUnder(ctx, primary, dir)
	if err != nil {
		return false, err
	}
	if tracked {
		return false, fmt.Errorf("in-repository worktree directory %s holds tracked files; choose another worktree_location dir", dir)
	}
	exclude, err := ReadLocalExclude(ctx, primary)
	if err != nil || exclude.Covers(dir) {
		return false, err
	}
	if err = os.MkdirAll(filepath.Dir(exclude.path), 0o755); err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(exclude.path), err)
	}
	line := dir + "/\n"
	if len(exclude.data) > 0 && exclude.data[len(exclude.data)-1] != '\n' {
		line = "\n" + line
	}
	file, err := os.OpenFile(exclude.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", exclude.path, err)
	}
	_, err = file.WriteString(line)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, fmt.Errorf("append %s: %w", exclude.path, err)
	}
	return true, nil
}

// LiteralGitPath reports whether every component of a slash-separated relative
// path uses only ASCII letters, digits, '.', '_', and '-' and none starts with
// '-' or is '.' or '..'. Such a path written to info/exclude is never a
// comment, negation, or glob, and is never pathspec magic (component-git-delivery).
func LiteralGitPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") {
		return false
	}
	for _, component := range strings.Split(path, "/") {
		if component == "" || component == "." || component == ".." || strings.HasPrefix(component, "-") {
			return false
		}
		for _, character := range component {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '.' || character == '_' || character == '-') {
				return false
			}
		}
	}
	return true
}

// TrackedUnder reports whether the index tracks any path under dir, reading
// dir as a literal pathspec.
func TrackedUnder(ctx context.Context, primary, dir string) (bool, error) {
	out, err := commandOutput(ctx, primary, "git", "--literal-pathspecs", "ls-files", "-z", "--", dir)
	if err != nil {
		return false, err
	}
	return out != "", nil
}
