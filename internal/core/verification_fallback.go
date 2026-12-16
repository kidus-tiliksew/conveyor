package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Fallback result surface (component-verification-runner "Fallback result"
// and invariant 46; component-verification-service invariant 58).
const (
	FallbackResultTarget = "fallback"
	FallbackResultMethod = "fallback_result"
	FallbackResultFile   = "fallback-result.json"
	// FallbackResultKey is the spool key of the runner's own capture. The
	// operation relay refuses it so only the runner records the result.
	FallbackResultKey = "fallback-result"
	// MaxFallbackResultBytes bounds the file; a larger one is refused unread.
	MaxFallbackResultBytes = MaxVerificationEvidenceBytes
	// FallbackResultTooLarge is the explanation of a result that cannot fit
	// one evidence item (component-verification-runner invariant 47).
	FallbackResultTooLarge = "result_too_large"
)

// Fallback result limits.
const (
	maxFallbackSkipReason = 1024
	maxFallbackItems      = 200
	maxFallbackItemID     = 256
	maxFallbackSummary    = 512
)

var fallbackItemKind = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// FallbackResult is the one JSON document a fallback child writes.
type FallbackResult struct {
	SchemaVersion int            `json:"schema_version"`
	SkipReason    *string        `json:"skip_reason"`
	Items         []FallbackItem `json:"items"`
}

// FallbackItem is one suite, package, or other unit the fallback ran.
type FallbackItem struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

// Failed returns the first item whose status is fail or error.
func (r FallbackResult) Failed() (FallbackItem, bool) {
	for _, item := range r.Items {
		if item.Status == "fail" || item.Status == "error" {
			return item, true
		}
	}
	return FallbackItem{}, false
}

// ParseFallbackResult applies every fallback result rule. It checks the raw
// shape first, because typed decoding enforces neither required keys, exact
// key spelling, nor null rules. The runner and the server success evaluator
// both call it, so one rule set governs both boundaries. The error names the
// broken rule.
func ParseFallbackResult(data []byte) (FallbackResult, error) {
	var out FallbackResult
	d := json.NewDecoder(bytes.NewReader(data))
	if err := uniqueVerificationJSON(d); err != nil {
		return out, fmt.Errorf("result must be one JSON value without duplicate keys: %v", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return out, fmt.Errorf("result must be one JSON value")
	}
	top, err := exactFallbackObject(data, "result", "schema_version", "skip_reason", "items")
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(top["schema_version"], &out.SchemaVersion); err != nil || bytes.ContainsAny(top["schema_version"], ".eE") || out.SchemaVersion != 1 {
		return out, fmt.Errorf("schema_version must be 1")
	}
	if !bytes.Equal(top["skip_reason"], []byte("null")) {
		var reason string
		if err := fallbackString(top["skip_reason"], &reason); err != nil {
			return out, fmt.Errorf("skip_reason must be null or a string")
		}
		if n := len(strings.TrimSpace(reason)); n == 0 || n > maxFallbackSkipReason {
			return out, fmt.Errorf("skip_reason must hold 1 to %d bytes after trimming", maxFallbackSkipReason)
		}
		out.SkipReason = &reason
	}
	var rawItems []json.RawMessage
	if len(top["items"]) == 0 || top["items"][0] != '[' || json.Unmarshal(top["items"], &rawItems) != nil {
		return out, fmt.Errorf("items must be an array")
	}
	if len(rawItems) > maxFallbackItems {
		return out, fmt.Errorf("items must hold at most %d entries", maxFallbackItems)
	}
	out.Items = make([]FallbackItem, 0, len(rawItems))
	seen := map[[2]string]bool{}
	for i, raw := range rawItems {
		field := fmt.Sprintf("items[%d]", i)
		fields, err := exactFallbackObject(raw, field, "kind", "id", "status", "summary")
		if err != nil {
			return out, err
		}
		var item FallbackItem
		for _, f := range []struct {
			name string
			into *string
		}{{"kind", &item.Kind}, {"id", &item.ID}, {"status", &item.Status}, {"summary", &item.Summary}} {
			if err := fallbackString(fields[f.name], f.into); err != nil {
				return out, fmt.Errorf("%s.%s must be a string", field, f.name)
			}
		}
		if !fallbackItemKind.MatchString(item.Kind) {
			return out, fmt.Errorf("%s.kind must match [a-z][a-z0-9_]{0,31}", field)
		}
		if len(item.ID) == 0 || len(item.ID) > maxFallbackItemID || strings.IndexFunc(item.ID, unicode.IsControl) >= 0 || !utf8.ValidString(item.ID) {
			return out, fmt.Errorf("%s.id must hold 1 to %d bytes with no control character", field, maxFallbackItemID)
		}
		key := [2]string{item.Kind, item.ID}
		if seen[key] {
			return out, fmt.Errorf("%s repeats kind %s and id %s", field, item.Kind, item.ID)
		}
		seen[key] = true
		switch item.Status {
		case "pass", "fail", "skipped", "error":
		default:
			return out, fmt.Errorf("%s.status must be pass, fail, skipped, or error", field)
		}
		if len(item.Summary) > maxFallbackSummary {
			return out, fmt.Errorf("%s.summary must hold at most %d bytes", field, maxFallbackSummary)
		}
		out.Items = append(out.Items, item)
	}
	if (out.SkipReason == nil) == (len(out.Items) == 0) {
		return out, fmt.Errorf("a result lists at least one item with a null skip_reason, or none with a skip_reason")
	}
	return out, nil
}

// exactFallbackObject decodes one JSON object and requires exactly the named
// keys, compared byte for byte.
func exactFallbackObject(data []byte, field string, keys ...string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	var out map[string]json.RawMessage
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &out) != nil {
		return nil, fmt.Errorf("%s must be a JSON object", field)
	}
	if len(out) != len(keys) {
		return nil, fmt.Errorf("%s must hold exactly the keys %s", field, strings.Join(keys, ", "))
	}
	for _, k := range keys {
		if _, ok := out[k]; !ok {
			return nil, fmt.Errorf("%s must hold exactly the keys %s", field, strings.Join(keys, ", "))
		}
	}
	return out, nil
}

// fallbackString decodes a JSON string, refusing null and other types.
func fallbackString(raw json.RawMessage, into *string) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return fmt.Errorf("expected string")
	}
	return json.Unmarshal(raw, into)
}
