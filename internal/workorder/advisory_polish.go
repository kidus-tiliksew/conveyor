package workorder

import (
	"context"
	"path"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// parseUnifiedDiffScope extracts changed repository-relative file paths and
// total added+removed line count from a unified diff. It flags binary patches
// so callers can fail closed when line counts cannot be audited.
func parseUnifiedDiffScope(diff string) (paths []string, totalLines int, binary bool) {
	seen := make(map[string]struct{})
	addPath := func(raw string) {
		p := strings.TrimSpace(raw)
		p = strings.TrimPrefix(p, "a/")
		p = strings.TrimPrefix(p, "b/")
		p = strings.TrimPrefix(p, "/")
		if p == "" || p == "/dev/null" || p == "dev/null" {
			return
		}
		cleaned := path.Clean(p)
		if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "..") {
			return
		}
		seen[cleaned] = struct{}{}
	}
	inHunk := false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			rest := strings.TrimPrefix(line, "diff --git ")
			if idx := strings.Index(rest, " b/"); idx > 0 {
				addPath(rest[:idx])
				addPath(rest[idx+1:])
			}
		case strings.HasPrefix(line, "+++ "):
			inHunk = false
			addPath(strings.TrimPrefix(line, "+++ "))
		case strings.HasPrefix(line, "--- "):
			inHunk = false
			addPath(strings.TrimPrefix(line, "--- "))
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case strings.HasPrefix(line, "GIT binary patch") || strings.HasPrefix(line, "Binary files "):
			binary = true
		case inHunk && strings.HasPrefix(line, "+"):
			totalLines++
		case inHunk && strings.HasPrefix(line, "-"):
			totalLines++
		}
	}
	paths = make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, totalLines, binary
}

func (s *Service) evaluateAdvisoryPolishScope(ctx context.Context, task core.Task, order core.WorkOrder, githubRepo, headSHA string, roundAdvisory []core.FindingLedgerEntry, citedSet map[string]struct{}, dispositions []core.FindingDisposition) (bool, string) {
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
	for _, f := range roundAdvisory {
		if core.NormalizePolishPath(f.Location) == "" {
			return false, "finding_missing_location"
		}
	}
	diff, diffErr := s.reviewDiffBetween(ctx, githubRepo, baselineSHA, headSHA)
	if diffErr != nil {
		return false, "diff_unreadable"
	}
	paths, totalLines, binary := parseUnifiedDiffScope(diff)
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
