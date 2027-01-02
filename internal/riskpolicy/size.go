package riskpolicy

import (
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/governedpath"
)

// FileLines is one changed file of a comparison with its line counts.
// PreviousPath is the old name of a renamed file. Additions counts lines on
// the new path and Deletions counts lines on the old path, so a rename out of
// or into a generated path counts only its non-generated side. A nil count
// means the reader did not learn it, which is never read as zero.
type FileLines struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previous_path,omitempty"`
	Additions    *int   `json:"additions"`
	Deletions    *int   `json:"deletions"`
	// Binary marks a file without text lines. It adds no line.
	Binary bool `json:"binary,omitempty"`
}

// FileInput is a caller's read of a comparison's changed files. Complete is
// false when the reader could not list every file or its counts; Reason says
// why.
type FileInput struct {
	Files    []FileLines
	Complete bool
	Reason   string
}

// Globs is a compiled list of governed-path globs. Compile it once per
// declaration and match every path against the same value.
type Globs struct {
	matchers []governedpath.Matcher
}

// CompileGlobs compiles every glob, and refuses the list when one is invalid.
func CompileGlobs(globs []string) (Globs, error) {
	out := Globs{matchers: make([]governedpath.Matcher, 0, len(globs))}
	for i, glob := range globs {
		matcher, err := governedpath.Compile(glob)
		if err != nil {
			return Globs{}, fmt.Errorf("glob %d: %w", i, err)
		}
		out.matchers = append(out.matchers, matcher)
	}
	return out, nil
}

// Match reports whether any glob matches path.
func (g Globs) Match(path string) bool {
	for _, matcher := range g.matchers {
		if matcher.Match(path) {
			return true
		}
	}
	return false
}

// maxInt is the largest int, spelled here so the package imports only pure
// packages.
const maxInt = int(^uint(0) >> 1)

// ErrLineCountUnknown reports a file whose line counts the reader did not
// give, so the total cannot be known.
var ErrLineCountUnknown = errors.New("a changed file has no line count")

// CountNonGeneratedLines adds the text lines of files outside generated.
// Deletions belong to the old path and additions to the new path. A binary
// file adds nothing. A missing or negative count, or a total past the int
// range, is an error, because a guessed total could hide a large change.
func CountNonGeneratedLines(files []FileLines, generated Globs) (int, error) {
	total := 0
	add := func(n int) error {
		if n < 0 {
			return errors.New("a changed file has a negative line count")
		}
		if total > maxInt-n {
			return errors.New("the changed line count is too large")
		}
		total += n
		return nil
	}
	for _, file := range files {
		if file.Path == "" {
			return 0, errors.New("a changed file has no path")
		}
		if file.Binary {
			continue
		}
		if file.Additions == nil || file.Deletions == nil {
			return 0, fmt.Errorf("%w: %s", ErrLineCountUnknown, file.Path)
		}
		oldPath := file.Path
		if file.PreviousPath != "" {
			oldPath = file.PreviousPath
		}
		if !generated.Match(file.Path) {
			if err := add(*file.Additions); err != nil {
				return 0, err
			}
		}
		if !generated.Match(oldPath) {
			if err := add(*file.Deletions); err != nil {
				return 0, err
			}
		}
	}
	return total, nil
}

// SizeFloor returns the highest minimum tier among thresholds that lines
// strictly exceeds, and the threshold that decided it. A count equal to a
// threshold does not exceed it. No threshold, or none exceeded, returns the
// empty tier and nil, so line count alone sets no floor.
func SizeFloor(thresholds []LineThreshold, lines int) (Tier, *LineThreshold) {
	var tier Tier
	var decisive *LineThreshold
	for i := range thresholds {
		threshold := thresholds[i]
		if lines <= threshold.AboveLines || !threshold.MinTier.Valid() {
			continue
		}
		// Among thresholds with the same tier, the largest one exceeded is
		// the one that explains the floor best.
		if decisive == nil || threshold.MinTier.Rank() > tier.Rank() ||
			(threshold.MinTier == tier && threshold.AboveLines > decisive.AboveLines) {
			tier, decisive = threshold.MinTier, &threshold
		}
	}
	return tier, decisive
}

// ChangedNames returns every new and old path of files, so a path rule sees
// both sides of a rename.
func ChangedNames(files []FileLines) []string {
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Path)
		if file.PreviousPath != "" {
			names = append(names, file.PreviousPath)
		}
	}
	return names
}
