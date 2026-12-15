package core

import (
	"errors"
	"fmt"
	"strings"
)

// MaxTaskTitleBytes bounds a task title in UTF-8 bytes, whether a caller
// supplied it or the server generated it (req-intake-and-triage AC-1.1,
// AC-1.3).
const MaxTaskTitleBytes = 200

// NormalizeTaskTitle applies the rules of an explicit task title: it trims
// surrounding whitespace and refuses an empty title, a title of more than one
// line, and a title over MaxTaskTitleBytes. Every intake surface and the
// offline draft check use it (req-intake-and-triage REQ-1, AC-1.3; DEC-176).
func NormalizeTaskTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	switch {
	case title == "":
		return "", errors.New("title must not be empty. Omit title to have one generated")
	case strings.ContainsAny(title, "\r\n"):
		return "", errors.New("title must be one line")
	case len(title) > MaxTaskTitleBytes:
		return "", fmt.Errorf("title must be at most %d bytes, not %d", MaxTaskTitleBytes, len(title))
	}
	return title, nil
}
