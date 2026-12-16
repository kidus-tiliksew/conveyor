package core

import (
	"fmt"
	"strings"
	"testing"
)

// TestParseFallbackResultRules gives one refusal per fallback result rule
// (component-verification-runner "Fallback result"); the runner and the
// server success evaluator share this parser.
func TestParseFallbackResultRules(t *testing.T) {
	item := func(kind, id, status, summary string) string {
		return fmt.Sprintf(`{"kind":%q,"id":%q,"status":%q,"summary":%q}`, kind, id, status, summary)
	}
	items := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = item("package", fmt.Sprintf("p%d", i), "pass", "")
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	valid := map[string]string{
		"items": `{"schema_version":1,"skip_reason":null,"items":[` + item("package", "./internal/core", "pass", "ok") + `]}`,
		"skip":  `{"schema_version":1,"skip_reason":"no Go file changed","items":[]}`,
		"limit": `{"schema_version":1,"skip_reason":null,"items":` + items(200) + `}`,
	}
	for name, data := range valid {
		if _, err := ParseFallbackResult([]byte(data)); err != nil {
			t.Fatalf("%s refused: %v", name, err)
		}
	}
	refused := map[string]string{
		"not JSON":             `{`,
		"two values":           `{"schema_version":1,"skip_reason":"x","items":[]} {}`,
		"duplicate key":        `{"schema_version":1,"schema_version":1,"skip_reason":"x","items":[]}`,
		"array":                `[]`,
		"missing skip_reason":  `{"schema_version":1,"items":[` + item("package", "a", "pass", "") + `]}`,
		"unknown key":          `{"schema_version":1,"skip_reason":"x","items":[],"extra":1}`,
		"case variant key":     `{"schema_version":1,"skip_reason":"x","Items":[]}`,
		"schema_version 2":     `{"schema_version":2,"skip_reason":"x","items":[]}`,
		"schema_version float": `{"schema_version":1.0,"skip_reason":"x","items":[]}`,
		"skip_reason number":   `{"schema_version":1,"skip_reason":1,"items":[]}`,
		"blank skip_reason":    `{"schema_version":1,"skip_reason":"  ","items":[]}`,
		"long skip_reason":     `{"schema_version":1,"skip_reason":"` + strings.Repeat("x", 1025) + `","items":[]}`,
		"items null":           `{"schema_version":1,"skip_reason":"x","items":null}`,
		"too many items":       `{"schema_version":1,"skip_reason":null,"items":` + items(201) + `}`,
		"item missing summary": `{"schema_version":1,"skip_reason":null,"items":[{"kind":"package","id":"a","status":"pass"}]}`,
		"item null summary":    `{"schema_version":1,"skip_reason":null,"items":[{"kind":"package","id":"a","status":"pass","summary":null}]}`,
		"item extra key":       `{"schema_version":1,"skip_reason":null,"items":[{"kind":"package","id":"a","status":"pass","summary":"","x":1}]}`,
		"item bad kind":        `{"schema_version":1,"skip_reason":null,"items":[` + item("Package", "a", "pass", "") + `]}`,
		"item empty id":        `{"schema_version":1,"skip_reason":null,"items":[` + item("package", "", "pass", "") + `]}`,
		"item control id":      `{"schema_version":1,"skip_reason":null,"items":[` + item("package", "a\tb", "pass", "") + `]}`,
		"item long id":         `{"schema_version":1,"skip_reason":null,"items":[` + item("package", strings.Repeat("a", 257), "pass", "") + `]}`,
		"item repeated":        `{"schema_version":1,"skip_reason":null,"items":[` + item("package", "a", "pass", "") + "," + item("package", "a", "fail", "") + `]}`,
		"item bad status":      `{"schema_version":1,"skip_reason":null,"items":[` + item("package", "a", "passed", "") + `]}`,
		"item long summary":    `{"schema_version":1,"skip_reason":null,"items":[` + item("package", "a", "pass", strings.Repeat("s", 513)) + `]}`,
		"no items and no skip": `{"schema_version":1,"skip_reason":null,"items":[]}`,
		"items beside a skip":  `{"schema_version":1,"skip_reason":"x","items":[` + item("package", "a", "pass", "") + `]}`,
	}
	for name, data := range refused {
		if _, err := ParseFallbackResult([]byte(data)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestFallbackResultFailed(t *testing.T) {
	for status, failed := range map[string]bool{"pass": false, "skipped": false, "fail": true, "error": true} {
		r, err := ParseFallbackResult([]byte(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":"a","status":"pass","summary":""},{"kind":"suite","id":"b","status":"` + status + `","summary":""}]}`))
		if err != nil {
			t.Fatal(err)
		}
		item, got := r.Failed()
		if got != failed || (failed && item.ID != "b") {
			t.Fatalf("%s: failed=%v item=%+v", status, got, item)
		}
	}
}
