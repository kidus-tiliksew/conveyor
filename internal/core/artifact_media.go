package core

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"strings"

	_ "golang.org/x/image/webp"
)

const MaxArtifactBytes = 25 << 20

func SupportedArtifactImage(mediaType string) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// ValidateArtifactMedia enforces component-artifacts
// (component-http-api, component-persistence; req-intake-and-triage REQ-1).
// Explicit non-image declarations retain their existing behavior.
type ArtifactMediaPolicy int

const TypedVerificationMedia ArtifactMediaPolicy = 1

func ValidateArtifactMedia(declared string, content []byte, policy ...ArtifactMediaPolicy) (string, error) {
	return validateArtifactMedia(declared, content, decodeArtifactImage, policy...)
}

// PreflightArtifactImage is ValidateArtifactMedia without the full decode. A
// caller that must act on an image over a limit, and not only refuse it, uses
// it to look for an *ArtifactImageLimitError. Success does not prove that the
// image is complete.
func PreflightArtifactImage(declared string, content []byte) error {
	_, err := validateArtifactMedia(declared, content, func(string, []byte) error { return nil })
	return err
}

// decodeArtifactImage decodes the entire image, not only its signature or
// configuration.
func decodeArtifactImage(mediaType string, content []byte) error {
	var err error
	if mediaType == "image/gif" {
		_, err = gif.DecodeAll(bytes.NewReader(content))
	} else {
		_, _, err = image.Decode(bytes.NewReader(content))
	}
	return err
}

// validateArtifactMedia takes the full decode as an argument, so a test can
// prove that an image over a limit never reaches it.
func validateArtifactMedia(declared string, content []byte, decode func(mediaType string, content []byte) error, policy ...ArtifactMediaPolicy) (string, error) {
	detected := strings.Split(http.DetectContentType(content), ";")[0]
	fail := func(err error) (string, error) {
		return "", fmt.Errorf("artifact media declared %q, detected %q: %w", declared, detected, err)
	}
	if len(content) > MaxArtifactBytes {
		return fail(fmt.Errorf("artifact exceeds 25 MiB"))
	}
	normalized := strings.TrimSpace(declared)
	if normalized != "" {
		var err error
		normalized, _, err = mime.ParseMediaType(normalized)
		if err != nil {
			return fail(fmt.Errorf("invalid media type: %w", err))
		}
		normalized = strings.ToLower(normalized)
	}
	inferred := normalized == "" || normalized == "application/octet-stream"
	if inferred {
		normalized = detected
	}
	if len(policy) == 1 && policy[0] == TypedVerificationMedia && strings.HasPrefix(normalized, "video/") {
		return validateVerificationRecording(normalized, content)
	}
	if !strings.HasPrefix(normalized, "image/") {
		if !inferred {
			return strings.TrimSpace(declared), nil
		}
		return http.DetectContentType(content), nil
	}
	if !SupportedArtifactImage(normalized) || !SupportedArtifactImage(detected) {
		return fail(fmt.Errorf("unsupported or invalid image; supported types are PNG, JPEG, GIF and WebP"))
	}
	if normalized != detected {
		return fail(fmt.Errorf("declared and detected image types differ; use %s", detected))
	}
	// The size check comes first, because the decode reserves memory for the
	// claimed size before it finds that pixels are missing.
	for _, check := range []func(string, []byte) error{preflightArtifactImage, decode} {
		err := check(detected, content)
		var limit *ArtifactImageLimitError
		if errors.As(err, &limit) {
			return fail(limit)
		}
		if err != nil {
			return fail(fmt.Errorf("corrupt image: %w", err))
		}
	}
	return detected, nil
}

// ValidateVerificationEvidenceArtifact is the byte policy of the legacy
// verification_evidence role. It normalizes the declared type and size with
// NormalizeVerificationEvidenceContentType, then runs the bounded MP4/WebM
// container check that typed retention uses, so a declared recording is
// byte-checked and a filename or declaration never establishes its type
// (req-review-gates-evidence AC-8.1; component-artifacts). Image declarations
// have already passed the full decode in ValidateArtifactMedia; this rechecks
// them so a direct caller cannot skip that step. It returns the type to store.
func ValidateVerificationEvidenceArtifact(contentType string, content []byte) (string, error) {
	normalized, err := NormalizeVerificationEvidenceContentType(contentType, int64(len(content)))
	if err != nil {
		return "", err
	}
	if _, err = ValidateArtifactMedia(normalized, content, TypedVerificationMedia); err != nil {
		return "", fmt.Errorf("verification evidence %s: %w", normalized, err)
	}
	return normalized, nil
}
