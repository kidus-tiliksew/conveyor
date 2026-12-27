package workorder

import (
	"context"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func parseHunkHeaderCounts(line string) (oldCount, newCount int, ok bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, false
	}
	rest := strings.TrimPrefix(line, "@@ ")
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, false
	}
	parts := strings.Fields(rest[:end])
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "-") || !strings.HasPrefix(parts[1], "+") {
		return 0, 0, false
	}
	parseRangeCount := func(spec string) (int, bool) {
		if idx := strings.IndexByte(spec, ','); idx >= 0 {
			n, err := strconv.Atoi(spec[idx+1:])
			return n, err == nil && n >= 0
		}
		return 1, true
	}
	oldCount, okOld := parseRangeCount(parts[0][1:])
	newCount, okNew := parseRangeCount(parts[1][1:])
	return oldCount, newCount, okOld && okNew
}

// diffSidePath reads one file name of a diff as a repository-relative path.
// Git writes a name with accents or control characters in quotes with escapes,
// and puts one letter and a slash before each name to mark its side. Only that
// one prefix goes, because a repository can have a top-level folder named a or
// b. The rename lines carry no prefix. It reports false for a name that it
// cannot read.
func diffSidePath(name, prefix string) (string, bool) {
	if strings.HasPrefix(name, `"`) {
		decoded, err := strconv.Unquote(name)
		if err != nil {
			return "", false
		}
		name = decoded
	}
	name, ok := strings.CutPrefix(name, prefix)
	if !ok || name == "" {
		return "", false
	}
	cleaned := path.Clean(name)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

// splitDiffGitHeader separates the two names of a "diff --git" line. Git puts
// no quotes around a name with spaces, so the line can have several readings.
// Two equal names settle it. A line that stays unclear reports false, and the
// other lines of the section must then name the files.
func splitDiffGitHeader(rest string) (oldName, newName string, ok bool) {
	if strings.HasPrefix(rest, `"`) {
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return "", "", false
		}
		newName, ok = strings.CutPrefix(rest[len(quoted):], " ")
		return quoted, newName, ok
	}
	// Git always quotes a name that has a quotation mark in it, so this mark
	// can only open the new name.
	if idx := strings.Index(rest, ` "`); idx > 0 {
		return rest[:idx], rest[idx+1:], true
	}
	if middle := len(rest) / 2; len(rest)%2 == 1 && rest[middle] == ' ' {
		oldName, newName = rest[:middle], rest[middle+1:]
		if strings.HasPrefix(oldName, "a/") && strings.HasPrefix(newName, "b/") && oldName[2:] == newName[2:] {
			return oldName, newName, true
		}
	}
	if strings.Count(rest, " b/") != 1 {
		return "", "", false
	}
	idx := strings.Index(rest, " b/")
	return rest[:idx], rest[idx+1:], true
}

// parseUnifiedDiffScope extracts changed repository-relative file paths and
// total added+removed line count from a unified diff. It flags binary patches
// so callers can fail closed when line counts cannot be audited. It reports
// readable false when a file section gives no path or a name that it cannot
// read, because a file that nobody sees must not pass as in scope.
func parseUnifiedDiffScope(diff string) (paths []string, totalLines int, binary, readable bool) {
	seen := make(map[string]struct{})
	readable = true
	inSection, sectionHasPath := false, false
	addPath := func(name, prefix string) {
		cleaned, ok := diffSidePath(name, prefix)
		if !ok {
			readable = false
			return
		}
		seen[cleaned] = struct{}{}
		sectionHasPath = true
	}
	// Git ends the name on a --- or +++ line with a tab when the name has a
	// space. A tab inside a name is always escaped, so this one is never part of
	// the name. The bare /dev/null marks a side with no file.
	addSide := func(name, prefix string) {
		if name = strings.TrimSuffix(name, "\t"); name != "/dev/null" {
			addPath(name, prefix)
		}
	}
	endSection := func() {
		if inSection && !sectionHasPath {
			readable = false
		}
	}
	oldRemaining, newRemaining := 0, 0
	for _, line := range strings.Split(diff, "\n") {
		inHunk := oldRemaining > 0 || newRemaining > 0
		switch {
		case strings.HasPrefix(line, "diff --git "):
			endSection()
			inSection, sectionHasPath = true, false
			oldRemaining, newRemaining = 0, 0
			if oldName, newName, ok := splitDiffGitHeader(strings.TrimPrefix(line, "diff --git ")); ok {
				addPath(oldName, "a/")
				addPath(newName, "b/")
			}
		case !inHunk && strings.HasPrefix(line, "+++ "):
			addSide(strings.TrimPrefix(line, "+++ "), "b/")
		case !inHunk && strings.HasPrefix(line, "--- "):
			addSide(strings.TrimPrefix(line, "--- "), "a/")
		case !inHunk && strings.HasPrefix(line, "rename from "):
			addPath(strings.TrimPrefix(line, "rename from "), "")
		case !inHunk && strings.HasPrefix(line, "rename to "):
			addPath(strings.TrimPrefix(line, "rename to "), "")
		case !inHunk && strings.HasPrefix(line, "@@ "):
			if oldCount, newCount, ok := parseHunkHeaderCounts(line); ok {
				oldRemaining, newRemaining = oldCount, newCount
			}
		case !inHunk && (strings.HasPrefix(line, "GIT binary patch") || strings.HasPrefix(line, "Binary files ")):
			binary = true
		case inHunk && strings.HasPrefix(line, `\ No newline at end of file`):
			// Hunk metadata line; does not consume old/new line counts.
		case inHunk && strings.HasPrefix(line, "+"):
			totalLines++
			if newRemaining > 0 {
				newRemaining--
			}
		case inHunk && strings.HasPrefix(line, "-"):
			totalLines++
			if oldRemaining > 0 {
				oldRemaining--
			}
		case inHunk && (strings.HasPrefix(line, " ") || line == ""):
			if oldRemaining > 0 {
				oldRemaining--
			}
			if newRemaining > 0 {
				newRemaining--
			}
		}
	}
	endSection()
	paths = make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, totalLines, binary, readable
}

func (s *Service) evaluateAdvisoryPolishScope(ctx context.Context, task core.Task, order core.WorkOrder, githubRepo, headSHA string, roundAdvisory []core.FindingLedgerEntry, citedSet map[string]struct{}, dispositions []core.FindingDisposition) (bool, string) {
	if !task.SetupContract.AdvisoryPolishSkipReview {
		return false, "advisory_polish_disabled"
	}
	baselineSHA := task.PolishBaselineSHA
	if baselineSHA == "" {
		baselineSHA = order.BaselineSHA
	}
	if baselineSHA == "" {
		return false, "missing_baseline"
	}
	if headSHA == baselineSHA {
		dispByID := make(map[string]core.FindingDisposition, len(dispositions))
		for _, d := range dispositions {
			dispByID[d.FindingID] = d
		}
		for _, f := range roundAdvisory {
			d, ok := dispByID[f.FindingID]
			if !ok || d.Status != core.FindingDispositionAcceptedAdvisory {
				return false, "unchanged_head_without_accepted_advisory"
			}
		}
		return true, ""
	}
	ancestry, ancestryErr := s.submissionAncestry(ctx, githubRepo, baselineSHA, headSHA)
	if ancestryErr != nil || ancestry.Status != "ahead" || ancestry.BehindBy != 0 {
		return false, "non_ancestor_head"
	}
	for _, f := range roundAdvisory {
		if core.NormalizePolishPath(f.Location) == "" {
			return false, "finding_missing_location"
		}
	}
	diff, diffErr := s.reviewDiffBetween(ctx, githubRepo, baselineSHA, headSHA)
	if diffErr != nil {
		return false, "diff_unreadable"
	}
	paths, totalLines, binary, readable := parseUnifiedDiffScope(diff)
	if !readable {
		return false, "diff_unreadable"
	}
	if binary {
		return false, "binary_diff"
	}
	for _, p := range paths {
		if _, ok := citedSet[p]; !ok {
			return false, "out_of_scope_path"
		}
	}
	if totalLines > task.SetupContract.AdvisoryPolishLineCap() {
		return false, "diff_cap_exceeded"
	}
	return true, ""
}

func (s *Service) submissionPolishFastClosed(ctx context.Context, order core.WorkOrder) (bool, error) {
	events, err := s.Store.ListCompactEvents(ctx, order.TaskID)
	if err != nil {
		return false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].JobID == order.JobID && events[i].Kind == "review.advisory_polish_fast_closed" {
			return true, nil
		}
	}
	return false, nil
}
