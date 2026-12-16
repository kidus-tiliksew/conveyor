package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseFallbackResultRedactsDuplicateKeysAndIDs(t *testing.T) {
	sentinels := []string{
		"credential-secret-fixture",
		"sk-AAAAAAAAAAAAAAAAAAAA",
		"user:pass",
		"token=credential-secret-fixture",
	}
	cases := []struct {
		name string
		data string
	}{
		{
			name: "duplicate top-level key",
			data: `{"schema_version":1,"credential-secret-fixture":1,"credential-secret-fixture":2,"skip_reason":null,"items":[{"kind":"suite","id":"a","status":"pass","summary":""}]}`,
		},
		{
			name: "duplicate item key",
			data: `{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":"a","status":"pass","summary":"","sk-AAAAAAAAAAAAAAAAAAAA":1,"sk-AAAAAAAAAAAAAAAAAAAA":2}]}`,
		},
		{
			name: "repeated item id with exact secret",
			data: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "credential-secret-fixture", "credential-secret-fixture"),
		},
		{
			name: "repeated item id with pattern secret",
			data: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "sk-AAAAAAAAAAAAAAAAAAAA", "sk-AAAAAAAAAAAAAAAAAAAA"),
		},
		{
			name: "repeated item id with credentialed url",
			data: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "https://user:pass@example.invalid/cb?token=credential-secret-fixture", "https://user:pass@example.invalid/cb?token=credential-secret-fixture"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseFallbackResult([]byte(tc.data))
			if err == nil {
				t.Fatal("expected ParseFallbackResult to fail")
			}
			for _, s := range sentinels {
				if strings.Contains(err.Error(), s) {
					t.Fatalf("error %q leaked %q", err.Error(), s)
				}
			}
		})
	}
}
