package core

import (
	"encoding/json"
	"fmt"
	"mime"
	"strings"
	"unicode/utf8"
)

// Size limits of the planning file types. A test suite or a note is text a
// worker reads whole, so it stays small. A mockup page may inline its styles
// and pictures, and a screenshot is a full-resolution image.
const (
	MaxPlanningJSONBytes  int64 = 2 << 20
	MaxPlanningHTMLBytes  int64 = 5 << 20
	MaxPlanningTextBytes  int64 = 2 << 20
	MaxPlanningImageBytes int64 = 10 << 20
)

// planningArtifactLimits names every media type a planning file may have and
// its size limit. GIF is left out: a mockup is a still screenshot.
var planningArtifactLimits = map[string]int64{
	"application/json": MaxPlanningJSONBytes,
	"text/html":        MaxPlanningHTMLBytes,
	"text/markdown":    MaxPlanningTextBytes,
	"text/plain":       MaxPlanningTextBytes,
	"image/png":        MaxPlanningImageBytes,
	"image/jpeg":       MaxPlanningImageBytes,
	"image/webp":       MaxPlanningImageBytes,
}

// PlanningArtifactMediaTypes lists the accepted planning file types in a
// fixed order, for refusal text and help text.
func PlanningArtifactMediaTypes() []string {
	return []string{"application/json", "text/html", "text/markdown", "text/plain", "image/png", "image/jpeg", "image/webp"}
}

// ValidatePlanningArtifact checks a planning file after ValidateArtifactMedia
// has checked its bytes, and returns the bare media type to store. Text types
// must be UTF-8, and a JSON file must parse, so a worker can read each one as
// text. Images already passed the full decode. The type comes from the
// declaration or the byte sniff, never from a file name.
func ValidatePlanningArtifact(contentType string, content []byte) (string, error) {
	media, _, err := mime.ParseMediaType(strings.TrimSpace(contentType))
	if err != nil {
		return "", fmt.Errorf("planning file type %q is invalid", contentType)
	}
	media = strings.ToLower(media)
	limit, ok := planningArtifactLimits[media]
	if !ok {
		return "", fmt.Errorf("planning file type %q is not accepted; use one of %s", media, strings.Join(PlanningArtifactMediaTypes(), ", "))
	}
	if len(content) == 0 {
		return "", fmt.Errorf("planning file is empty")
	}
	if int64(len(content)) > limit {
		return "", fmt.Errorf("planning file of type %s exceeds the %d byte limit", media, limit)
	}
	if strings.HasPrefix(media, "image/") {
		return media, nil
	}
	if !utf8.Valid(content) {
		return "", fmt.Errorf("planning file of type %s is not valid UTF-8 text", media)
	}
	if media == "application/json" && !json.Valid(content) {
		return "", fmt.Errorf("planning file of type application/json does not hold valid JSON")
	}
	return media, nil
}
