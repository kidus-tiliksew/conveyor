package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestNormalizeEnvironmentPreviewURL(t *testing.T) {
	for value, want := range map[string]string{
		"":                                 "",
		"https://staging.example.test":     "https://staging.example.test",
		"HTTPS://Staging.Example.test/App": "https://staging.example.test/App",
		"http://localhost:3000/":           "http://localhost:3000/",
		"http://127.0.0.1:8080":            "http://127.0.0.1:8080",
		"https://[2001:db8::1]:8443/x":     "https://[2001:db8::1]:8443/x",
		"https://example.test/caf%C3%A9%20menu/@team":                                            "https://example.test/caf%C3%A9%20menu/@team",
		"https://example.test/builds/0123456789abcdef0123456789abcdef01234567/":                  "https://example.test/builds/0123456789abcdef0123456789abcdef01234567/",
		"https://id-preview--6f9619ff-8b86-d011-b42d-00c04fc964ff.example.test/password-reset/a": "https://id-preview--6f9619ff-8b86-d011-b42d-00c04fc964ff.example.test/password-reset/a",
		"https://example.test/token/refresh":                                                     "https://example.test/token/refresh",
		"https://example.test/users/password/Reset":                                              "https://example.test/users/password/Reset",
		"https://example.test/a..b/.well-known/x...":                                             "https://example.test/a..b/.well-known/x...",
		"https://example.test/tokens/":                                                           "https://example.test/tokens/",
		"http://token:8080/app/x":                                                                "http://token:8080/app/x",
	} {
		if got, err := NormalizeEnvironmentPreviewURL(value); err != nil || got != want || SafeEnvironmentPreviewURL(got) != want {
			t.Errorf("%q = %q, %v, want %q", value, got, err, want)
		}
	}
	token := "ghp_Conformance0123456789abcdefABCDEF012"
	for _, value := range []string{
		" ", "example.test", "/path", "//example.test", "https:example.test", "https:/example.test", "https:///path", "https://", "ftp://example.test", "javascript:alert(1)", "data:text/html,x", "file:///etc/passwd",
		"https://user@example.test", "https://user:pass@example.test", "https://@example.test", "https://example.test@evil.test", "https://user%40example.test", "https://example.test/user:pass@host",
		"https://example.test?x", "https://example.test/#x", "https://example.test/a;b", "https://example.test/a=b", "https://example.test/a&b", "https://example.test\\evil", "https://example.test/a b", "https://example.test/\n", "https://example.test/\x00", "https://example.test/é",
		"https://exa mple.test", "https://example..test", "https://-a.test", "https://ex_ample.test", "https://example.test.", "https://example.test:", "https://example.test:0", "https://example.test:65536", "https://example.test:80a", "https://1.2.3", "https://0x7f.1", "https://999.1.1.1", "https://[::1", "https://[fe80::1%25eth0]/",
		"https://example.test/%", "https://example.test/%zz", "https://example.test/%2", "https://example.test/%2574", "https://example.test/%74oken", "https://example.test/%2f", "https://example.test/%3Ftoken", "https://example.test/%0a", "https://example.test/%ff", "https://example.test/%E2%80%AE", "https://example.test/%C2%85",
		"https://example.test/" + token, "https://" + strings.ReplaceAll(token, "_", "-") + "0Aa.example.test", "https://example.test/cv_env_envkey_Ab3dE6gH9jK2mN5p_Ab3dE6gH9jK2mN5pQ8sT1vW4y", "https://example.test/token/abc123", "https://hooks.slack.com/services/T0/B0/x", "https://HOOKS.SLACK.COM/services/T0/B0/x", "https://example.test/password/reset/../hunter", "https://example.test/a/./b", "https://example.test/..", "https://example.test/.", "https://example.test/password/%2e%2e/x", "https://example.test/password/reset/hunter", "https://example.test/token/new/list/hunter", "https://example.test/password/hunter", "https://example.test/token/ABCDEFabcdefABCDEFabcdef", "https://example.test/api-keys//hunter", "https://example.test/token/refresh/token/hunter", "https://example.test/password:hunter", "https://example.test/AKIAIOSFODNN7EXAMPLE", "https://example.test/s/Zk3v9QpL7xRt2WbN8mYc4HfD",
		"https://example.test/" + strings.Repeat("a", 2048),
	} {
		got, err := NormalizeEnvironmentPreviewURL(value)
		var field *EnvironmentFieldError
		if !errors.As(err, &field) || field.Field != "preview_url" || got != "" || SafeEnvironmentPreviewURL(value) != "" {
			t.Errorf("%q = %q, %v, want a refusal", value, got, err)
			continue
		}
		if len(value) > 12 && strings.Contains(err.Error(), value[8:]) {
			t.Errorf("the refusal of %q repeats it", value)
		}
	}
}

// Every known shape is refused inside other text, and ordinary names that only
// contain a prefix pass.
func TestForeignCredentialShapes(t *testing.T) {
	letters := strings.Repeat("abcde", 4)
	for text, want := range map[string]bool{
		"sk_live_" + letters: true, "use rk_test_" + letters: true, "a/glpat-" + letters: true, "x=npm_" + letters: true, "_AKIA" + strings.Repeat("Q", 16): true, "glpat%2D" + letters: true,
		"https://u:p@host": true, "see Hooks.Slack.com/services/T0": true,
		"task_test_environment": false, "risk_test_environmentforeveryone": false, "disk_live_" + letters: false, "sk_test_environment": false, "ask ops@example.test: now": false,
	} {
		if got := holdsForeignCredentialShape(text); got != want {
			t.Errorf("%q = %t, want %t", text, got, want)
		}
	}
}

// An unsafe link that an older or foreign writer stored reaches no reader.
func TestUnsafeStoredPreviewURLIsLeftOut(t *testing.T) {
	for _, stored := range []string{"https://user:pass@example.test", "https://example.test/password/reset/../hunter"} {
		var environment Environment
		if err := ApplyEnvironmentRow(&environment, []byte(`{}`), []byte(`[]`), nil, nil, &stored); err != nil || environment.PreviewURL != "" {
			t.Fatalf("read %q, %v", environment.PreviewURL, err)
		}
		var proposal EnvironmentProposal
		if err := proposal.ReadEnvironmentProposalPayload(core.JSONPayload(EnvironmentProposalPayload{PreviewURL: &stored})); err != nil || *proposal.Payload.PreviewURL != "" {
			t.Fatalf("read proposal %q, %v", *proposal.Payload.PreviewURL, err)
		}
	}
}
