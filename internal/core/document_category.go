package core

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxDocumentCategoryLength bounds a category in characters. A category is a
// short tree heading, so a longer value is almost certainly pasted text.
const MaxDocumentCategoryLength = 80

// ErrInvalidCategory marks a category value that the corpus refuses. Every
// backend, the HTTP layer, planning and the CLI share it, so each reports
// the same refusal for the same value.
var ErrInvalidCategory = errors.New("invalid_category")

// NormalizeDocumentCategory trims surrounding space and checks a category.
// A requirement may have no category, so required is false for requirements.
// A System Design always keeps one, so required is true for designs.
func NormalizeDocumentCategory(raw string, required bool) (string, error) {
	category := strings.TrimSpace(raw)
	if category == "" {
		if required {
			return "", fmt.Errorf("%w: a System Design category cannot be empty", ErrInvalidCategory)
		}
		return "", nil
	}
	if !utf8.ValidString(category) {
		return "", fmt.Errorf("%w: category must be valid UTF-8", ErrInvalidCategory)
	}
	if n := utf8.RuneCountInString(category); n > MaxDocumentCategoryLength {
		return "", fmt.Errorf("%w: category has %d characters; the limit is %d", ErrInvalidCategory, n, MaxDocumentCategoryLength)
	}
	for _, r := range category {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: category cannot contain control characters or line breaks", ErrInvalidCategory)
		}
	}
	return category, nil
}
