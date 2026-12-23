package core

import (
	"net/url"
	"strconv"
	"strings"
)

// TaskIssueSource is a task source read as a GitHub issue reference. Slug and
// RawNumber hold the text as the source wrote it, also when it names no issue,
// so publication can report a foreign repository before an invalid number.
type TaskIssueSource struct {
	Slug      string
	RawNumber string
	// Number is the positive issue number, or 0 when RawNumber is not one.
	Number int
	// Issue is true when Slug is one nonempty owner and one nonempty
	// repository, and Number is positive.
	Issue bool
}

// ParseTaskIssueSource reads a trimmed task source as github:<slug>#<number>
// or as a github.com issue URL. It is the one reader of issue sources for
// publication and for intake (component-task-lifecycle). It keeps the letter
// case, because approved-plan publication compares the slug as stored. A
// caller that ignores case folds the source first.
func ParseTaskIssueSource(source string) TaskIssueSource {
	source = strings.TrimSpace(source)
	var parsed TaskIssueSource
	if value, ok := strings.CutPrefix(source, "github:"); ok {
		parsed.Slug, parsed.RawNumber, _ = strings.Cut(value, "#")
	} else if link, err := url.Parse(source); err == nil && strings.EqualFold(link.Host, "github.com") {
		parts := strings.Split(strings.Trim(link.Path, "/"), "/")
		if len(parts) == 4 && parts[2] == "issues" {
			parsed.Slug, parsed.RawNumber = parts[0]+"/"+parts[1], parts[3]
		}
	}
	if number, err := strconv.Atoi(parsed.RawNumber); err == nil && number > 0 {
		parsed.Number = number
	}
	owner, repo, _ := strings.Cut(parsed.Slug, "/")
	parsed.Issue = parsed.Number > 0 && owner != "" && repo != "" && !strings.Contains(repo, "/")
	return parsed
}

// TaskSourceNamesIssue reports whether a source names a GitHub issue of any
// repository, in any letter case. Only issue intake records such a source
// (req-intake-and-triage REQ-4; component-task-lifecycle).
func TaskSourceNamesIssue(source string) bool {
	return ParseTaskIssueSource(strings.ToLower(source)).Issue
}
