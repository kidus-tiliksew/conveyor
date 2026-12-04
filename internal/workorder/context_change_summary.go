package workorder

import (
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// reviewDiffInlineLimit is the largest comparison text a review order carries
// inline; above it the order carries no text and the seat pages the change
// (component-work-orders invariant 27; DEC-157(2)).
const reviewDiffInlineLimit = 32 << 10

// reviewPRDescriptionInlineLimit is the largest pull request description a
// review order carries inline; the rest is paged by digest
// (component-work-orders invariant 27; DEC-157(4)).
const reviewPRDescriptionInlineLimit = 16 << 10

// ChangeSummary lists one entry per changed path of a review order's
// comparison. It is never cut (component-work-orders invariant 27;
// DEC-157(1)).
type ChangeSummary struct {
	Files      []DiffChangeSummary `json:"files"`
	FileCount  int                 `json:"file_count"`
	TotalBytes int                 `json:"total_bytes"`
	DiffInline bool                `json:"diff_inline"`
}

// DiffChangeSummary is one changed path's kind and line counts. Added and
// Removed are zero for a binary file.
type DiffChangeSummary struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previous_path,omitempty"`
	Kind         string `json:"kind"`
	Binary       bool   `json:"binary"`
	Added        int    `json:"added"`
	Removed      int    `json:"removed"`
	PatchBytes   int    `json:"patch_bytes"`
}

// diffEntry is one changed path's patch text, in diff order.
type diffEntry struct {
	summary DiffChangeSummary
	text    string
}

// ParseChangeSummary reads a unified diff's per-path kinds and line counts
// from text the order already holds, so no forge call is repeated. Entries
// stay in diff order so patch_bytes matches the text a page reads
// (component-work-orders invariant 27; DEC-157(1), DEC-157(2)).
func ParseChangeSummary(diff string) *ChangeSummary {
	entries := parseDiffEntries(diff)
	summary := &ChangeSummary{
		Files:      make([]DiffChangeSummary, 0, len(entries)),
		FileCount:  len(entries),
		TotalBytes: len(diff),
		DiffInline: len(diff) <= reviewDiffInlineLimit,
	}
	for _, entry := range entries {
		summary.Files = append(summary.Files, entry.summary)
	}
	return summary
}

// parseDiffEntries splits a unified diff at each diff --git line and
// summarizes each entry's patch text.
func parseDiffEntries(diff string) []diffEntry {
	var starts []int
	for from := 0; from < len(diff); {
		index := strings.Index(diff[from:], "diff --git ")
		if index < 0 {
			break
		}
		position := from + index
		if position == 0 || diff[position-1] == '\n' {
			starts = append(starts, position)
		}
		from = position + len("diff --git ")
	}
	if len(starts) == 0 {
		return nil
	}
	entries := make([]diffEntry, 0, len(starts))
	for index, start := range starts {
		end := len(diff)
		if index+1 < len(starts) {
			end = starts[index+1]
		}
		text := diff[start:end]
		entries = append(entries, diffEntry{summary: summarizeDiffEntry(text), text: text})
	}
	return entries
}

// summarizeDiffEntry reads one entry's paths, kind, binary flag, and added and
// removed line counts. Line counts start at the first hunk header, so the
// file headers never count and a content line that starts with ++ or -- does.
func summarizeDiffEntry(text string) DiffChangeSummary {
	summary := DiffChangeSummary{}
	var newPath, oldPath, renameFrom, renameTo, copyFrom, copyTo string
	var hasNewPath, hasOldPath bool
	newFile, deletedFile, modeLine, hasHunk, binary := false, false, false, false, false
	added, removed := 0, 0
	for _, line := range strings.Split(text, "\n") {
		if hasHunk {
			// A hunk body line that starts with +++ or --- is content, not a
			// file header, so it counts.
			if strings.HasPrefix(line, "+") {
				added++
			} else if strings.HasPrefix(line, "-") {
				removed++
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
		case strings.HasPrefix(line, "new file mode "):
			newFile = true
		case strings.HasPrefix(line, "deleted file mode "):
			deletedFile = true
		case strings.HasPrefix(line, "old mode "), strings.HasPrefix(line, "new mode "):
			modeLine = true
		case strings.HasPrefix(line, "rename from "):
			renameFrom = decodeDiffHeader(strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			renameTo = decodeDiffHeader(strings.TrimPrefix(line, "rename to "))
		case strings.HasPrefix(line, "copy from "):
			copyFrom = decodeDiffHeader(strings.TrimPrefix(line, "copy from "))
		case strings.HasPrefix(line, "copy to "):
			copyTo = decodeDiffHeader(strings.TrimPrefix(line, "copy to "))
		case strings.HasPrefix(line, "Binary files "), line == "GIT binary patch":
			binary = true
		case strings.HasPrefix(line, "@@"):
			hasHunk = true
		case strings.HasPrefix(line, "+++ "):
			if path, ok := core.DecodeDiffPath(strings.TrimPrefix(line, "+++ "), "b/"); ok {
				newPath, hasNewPath = path, true
			}
		case strings.HasPrefix(line, "--- "):
			if path, ok := core.DecodeDiffPath(strings.TrimPrefix(line, "--- "), "a/"); ok {
				oldPath, hasOldPath = path, true
			}
		}
	}
	fallbackOld, fallbackNew, hasFallback := diffGitPaths(text)
	switch {
	case newFile:
		summary.Kind = "added"
		summary.Path = firstNonEmpty(newPath, fallbackNew)
	case deletedFile:
		summary.Kind = "deleted"
		summary.Path = firstNonEmpty(oldPath, fallbackOld)
	case renameFrom != "" || renameTo != "":
		summary.Kind = "renamed"
		summary.PreviousPath = firstNonEmpty(renameFrom, fallbackOld)
		summary.Path = firstNonEmpty(renameTo, fallbackNew)
	case copyFrom != "" || copyTo != "":
		summary.Kind = "copied"
		summary.PreviousPath = firstNonEmpty(copyFrom, fallbackOld)
		summary.Path = firstNonEmpty(copyTo, fallbackNew)
	case modeLine && !hasHunk && !binary:
		summary.Kind = "mode_changed"
		summary.Path = summaryPath(newPath, hasNewPath, oldPath, hasOldPath, fallbackNew, fallbackOld, hasFallback)
	default:
		summary.Kind = "modified"
		summary.Path = summaryPath(newPath, hasNewPath, oldPath, hasOldPath, fallbackNew, fallbackOld, hasFallback)
	}
	if binary {
		summary.Binary = true
		added, removed = 0, 0
	}
	summary.Added, summary.Removed = added, removed
	summary.PatchBytes = len(text)
	return summary
}

func summaryPath(newPath string, hasNew bool, oldPath string, hasOld bool, fallbackNew, fallbackOld string, _ bool) string {
	if hasNew {
		return newPath
	}
	if hasOld {
		return oldPath
	}
	return firstNonEmpty(fallbackNew, fallbackOld)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// decodeDiffHeader unquotes a rename or copy header name. Those lines carry no
// a/ or b/ prefix.
func decodeDiffHeader(raw string) string {
	path, ok := core.DecodeDiffPath(raw, "")
	if !ok {
		return ""
	}
	return path
}

// diffGitPaths reads the old and new names from a diff --git line using the
// same half-split rule DiffChangedPaths uses. It returns false when the line
// proves neither path.
func diffGitPaths(text string) (string, string, bool) {
	const marker = "diff --git "
	start := strings.Index(text, marker)
	if start < 0 {
		return "", "", false
	}
	end := strings.Index(text[start:], "\n")
	line := text[start:]
	if end >= 0 {
		line = text[start : start+end]
	}
	rest := strings.TrimPrefix(line, marker)
	if strings.HasPrefix(rest, `"`) {
		first, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return "", "", false
		}
		second := strings.TrimPrefix(rest[len(first):], " ")
		oldPath, oldOK := core.DecodeDiffPath(first, "a/")
		newPath, newOK := core.DecodeDiffPath(second, "b/")
		if !oldOK || !newOK {
			return "", "", false
		}
		return oldPath, newPath, true
	}
	plain := strings.TrimPrefix(rest, "a/")
	if plain == rest {
		return "", "", false
	}
	if half := (len(plain) - len(" b/")) / 2; half > 0 && plain[half:] == " b/"+plain[:half] {
		return plain[:half], plain[:half], true
	}
	return "", "", false
}
