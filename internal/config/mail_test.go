package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Mail provider resolution (req-outbound-email AC-1.1 to AC-1.5;
// component-email-delivery invariant 2 and its Verification section).

const (
	testResendKey    = "re_test_key_do_not_echo"
	testSMTPPassword = "smtp-password-do-not-echo"
	testSMTPUser     = "smtp-user-do-not-echo"
)

func lookup(env map[string]string) func(string) string {
	return func(name string) string { return env[name] }
}

func TestMailConfigProviderResolution(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want MailConfig
	}{
		{
			name: "nothing set disables mail",
			env:  map[string]string{},
			want: MailConfig{Provider: MailProviderNone},
		},
		{
			name: "a sender alone disables mail",
			env:  map[string]string{MailFromEnv: "conveyor@example.test", SMTPFromEnv: "smtp@example.test"},
			want: MailConfig{Provider: MailProviderNone},
		},
		{
			name: "explicit none wins over every provider variable",
			env: map[string]string{
				MailProviderEnv: "none", ResendAPIKeyEnv: testResendKey, SMTPHostEnv: "smtp.example.test",
				MailFromEnv: "not an address", SMTPTLSEnv: "bogus", SMTPPortEnv: "0",
			},
			want: MailConfig{Provider: MailProviderNone},
		},
		{
			name: "explicit none is case insensitive",
			env:  map[string]string{MailProviderEnv: " NONE ", ResendAPIKeyEnv: testResendKey},
			want: MailConfig{Provider: MailProviderNone},
		},
		{
			name: "auto detects resend with defaults",
			env:  map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "Conveyor <conveyor@example.test>"},
			want: MailConfig{Provider: MailProviderResend, From: "Conveyor <conveyor@example.test>", Resend: ResendMailConfig{APIKey: testResendKey, BaseURL: DefaultResendBaseURL}},
		},
		{
			name: "auto detects smtp with defaults and the legacy sender",
			env:  map[string]string{SMTPHostEnv: "smtp.example.test", SMTPFromEnv: "conveyor@example.test", SMTPUsernameEnv: testSMTPUser, SMTPPasswordEnv: testSMTPPassword},
			want: MailConfig{Provider: MailProviderSMTP, From: "conveyor@example.test", SMTP: SMTPMailConfig{Host: "smtp.example.test", Port: DefaultSMTPPort, Username: testSMTPUser, Password: testSMTPPassword}},
		},
		{
			name: "explicit resend ignores smtp host",
			env: map[string]string{
				MailProviderEnv: "resend", ResendAPIKeyEnv: testResendKey, SMTPHostEnv: "smtp.example.test",
				MailFromEnv: "conveyor@example.test", ResendBaseURLEnv: "https://resend.proxy.example/api/",
				MailReplyToEnv: "Support <support@example.test>", SMTPTLSEnv: "bogus",
			},
			want: MailConfig{Provider: MailProviderResend, From: "conveyor@example.test", ReplyTo: "Support <support@example.test>", Resend: ResendMailConfig{APIKey: testResendKey, BaseURL: "https://resend.proxy.example/api"}},
		},
		{
			name: "explicit smtp ignores the resend key",
			env: map[string]string{
				MailProviderEnv: "SMTP", ResendAPIKeyEnv: testResendKey, SMTPHostEnv: "smtp.example.test",
				SMTPPortEnv: "465", SMTPTLSEnv: "Implicit", MailFromEnv: "conveyor@example.test",
			},
			want: MailConfig{Provider: MailProviderSMTP, From: "conveyor@example.test", SMTP: SMTPMailConfig{Host: "smtp.example.test", Port: 465, TLS: SMTPTLSImplicit}},
		},
		{
			name: "CONVEYOR_MAIL_FROM takes precedence over CONVEYOR_SMTP_FROM",
			env:  map[string]string{SMTPHostEnv: "smtp.example.test", MailFromEnv: "mail@example.test", SMTPFromEnv: "smtp@example.test", SMTPTLSEnv: "none", SMTPPortEnv: "2525"},
			want: MailConfig{Provider: MailProviderSMTP, From: "mail@example.test", SMTP: SMTPMailConfig{Host: "smtp.example.test", Port: 2525, TLS: SMTPTLSNone}},
		},
		{
			name: "IPv6 literal host and padded b64token key are accepted",
			env:  map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "::1", SMTPFromEnv: "smtp@example.test", ResendAPIKeyEnv: "re_A-b.c~d+e/f=="},
			want: MailConfig{Provider: MailProviderSMTP, From: "smtp@example.test", SMTP: SMTPMailConfig{Host: "::1", Port: DefaultSMTPPort}},
		},
		{
			name: "IPv4 host with trailing dot name",
			env:  map[string]string{SMTPHostEnv: "relay_1.example.test.", SMTPFromEnv: "smtp@example.test"},
			want: MailConfig{Provider: MailProviderSMTP, From: "smtp@example.test", SMTP: SMTPMailConfig{Host: "relay_1.example.test.", Port: DefaultSMTPPort}},
		},
		{
			name: "explicit none ignores line breaks",
			env:  map[string]string{MailProviderEnv: "none", ResendAPIKeyEnv: "\n", SMTPHostEnv: "a:1", MailFromEnv: "\r"},
			want: MailConfig{Provider: MailProviderNone},
		},
		{
			name: "starttls override",
			env:  map[string]string{SMTPHostEnv: "smtp.example.test", SMTPFromEnv: "smtp@example.test", SMTPTLSEnv: "starttls", SMTPPortEnv: "465"},
			want: MailConfig{Provider: MailProviderSMTP, From: "smtp@example.test", SMTP: SMTPMailConfig{Host: "smtp.example.test", Port: 465, TLS: SMTPTLSStartTLS}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mailConfigFromLookup(lookup(tc.env))
			if err != nil {
				t.Fatalf("error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("config=%+v want %+v", got.debug(), tc.want.debug())
			}
		})
	}
}

// debug prints every field, secrets included, for test failure output only.
func (c MailConfig) debug() string {
	return fmt.Sprintf("{Provider:%q From:%q ReplyTo:%q Resend:%+v SMTP:%+v}", c.Provider, c.From, c.ReplyTo, c.Resend, c.SMTP)
}

func TestMailConfigRefusals(t *testing.T) {
	secrets := map[string]string{ResendAPIKeyEnv: testResendKey, SMTPUsernameEnv: testSMTPUser, SMTPPasswordEnv: testSMTPPassword}
	with := func(env map[string]string) map[string]string {
		out := map[string]string{}
		for key, value := range secrets {
			out[key] = value
		}
		for key, value := range env {
			out[key] = value
		}
		return out
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"ambiguous auto detection", with(map[string]string{SMTPHostEnv: "smtp.example.test", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_RESEND_API_KEY and CONVEYOR_SMTP_HOST are both set"},
		{"unknown provider", with(map[string]string{MailProviderEnv: "sendgrid"}), "CONVEYOR_MAIL_PROVIDER must be resend, smtp, or none"},
		{"explicit resend without key", map[string]string{MailProviderEnv: "resend", MailFromEnv: "conveyor@example.test", SMTPPasswordEnv: testSMTPPassword}, "needs CONVEYOR_RESEND_API_KEY"},
		{"explicit resend without sender", with(map[string]string{MailProviderEnv: "resend"}), "needs CONVEYOR_MAIL_FROM or CONVEYOR_SMTP_FROM"},
		{"explicit smtp without host", with(map[string]string{MailProviderEnv: "smtp", MailFromEnv: "conveyor@example.test"}), "needs CONVEYOR_SMTP_HOST"},
		{"explicit smtp without sender", map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test", SMTPPasswordEnv: testSMTPPassword}, "needs CONVEYOR_MAIL_FROM or CONVEYOR_SMTP_FROM"},
		{"legacy host without sender", map[string]string{SMTPHostEnv: "smtp.example.test", SMTPPasswordEnv: testSMTPPassword}, "needs CONVEYOR_MAIL_FROM or CONVEYOR_SMTP_FROM"},
		{"invalid mail sender", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "not-an-address " + testResendKey}, "CONVEYOR_MAIL_FROM must be one valid email address"},
		{"sender list", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "a@example.test, b@example.test"}, "CONVEYOR_MAIL_FROM must be one valid email address"},
		{"sender with line break", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "a@example.test\r\nBcc: b@example.test"}, "CONVEYOR_MAIL_FROM must not contain a line break"},
		{"invalid legacy sender", map[string]string{SMTPHostEnv: "smtp.example.test", SMTPFromEnv: testSMTPPassword}, "CONVEYOR_SMTP_FROM must be one valid email address"},
		{"invalid reply-to", with(map[string]string{MailProviderEnv: "resend", MailFromEnv: "conveyor@example.test", MailReplyToEnv: "reply " + testResendKey}), "CONVEYOR_MAIL_REPLY_TO must be one valid email address"},
		{"plain http resend base", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "conveyor@example.test", ResendBaseURLEnv: "http://api.resend.com"}, "CONVEYOR_RESEND_BASE_URL must be an https URL"},
		{"resend base with credentials", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "conveyor@example.test", ResendBaseURLEnv: "https://user:" + testResendKey + "@api.resend.com"}, "CONVEYOR_RESEND_BASE_URL must be an https URL"},
		{"resend base with query", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "conveyor@example.test", ResendBaseURLEnv: "https://api.resend.com/?key=" + testResendKey}, "CONVEYOR_RESEND_BASE_URL must be an https URL"},
		{"smtp port zero", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test", MailFromEnv: "conveyor@example.test", SMTPPortEnv: "0"}), "CONVEYOR_SMTP_PORT must be a number from 1 to 65535"},
		{"smtp port too large", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test", MailFromEnv: "conveyor@example.test", SMTPPortEnv: "65536"}), "CONVEYOR_SMTP_PORT must be a number from 1 to 65535"},
		{"smtp port not a number", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test", MailFromEnv: "conveyor@example.test", SMTPPortEnv: "submission"}), "CONVEYOR_SMTP_PORT must be a number from 1 to 65535"},
		{"smtp tls value", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test", MailFromEnv: "conveyor@example.test", SMTPTLSEnv: "opportunistic"}), "CONVEYOR_SMTP_TLS must be starttls, implicit, or none"},
		{"smtp host with line break", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test\r\nRCPT", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_SMTP_HOST must not contain a line break"},
		{"smtp host with port", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp.example.test:2525", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_SMTP_HOST must be a host name or an IP address with no port"},
		{"auto smtp host with port", map[string]string{SMTPHostEnv: "smtp.example.test:587", MailFromEnv: "conveyor@example.test", SMTPPasswordEnv: testSMTPPassword}, "CONVEYOR_SMTP_HOST must be a host name or an IP address with no port"},
		{"smtp bracketed IPv6 with port", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "[::1]:25", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_SMTP_HOST must be a host name or an IP address with no port"},
		{"smtp bracketed IPv6", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "[::1]", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_SMTP_HOST must be a host name or an IP address with no port"},
		{"smtp host URL", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "smtp://smtp.example.test", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_SMTP_HOST must be a host name or an IP address with no port"},
		{"smtp host bad label", with(map[string]string{MailProviderEnv: "smtp", SMTPHostEnv: "-smtp.example.test", MailFromEnv: "conveyor@example.test"}), "CONVEYOR_SMTP_HOST must be a host name or an IP address with no port"},
		{"smtp host only line break", map[string]string{SMTPHostEnv: "\n", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_SMTP_HOST must not contain a line break"},
		{"resend key with space", map[string]string{ResendAPIKeyEnv: "re_part one", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must be one Bearer token"},
		{"resend key with control character", map[string]string{ResendAPIKeyEnv: "re_part\x01one", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must be one Bearer token"},
		{"resend key with non-ASCII", map[string]string{ResendAPIKeyEnv: "re_ключ", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must be one Bearer token"},
		{"resend key with colon", map[string]string{ResendAPIKeyEnv: "re:part", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must be one Bearer token"},
		{"resend key only padding", map[string]string{ResendAPIKeyEnv: "==", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must be one Bearer token"},
		{"resend key trailing line break", map[string]string{ResendAPIKeyEnv: testResendKey + "\n", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must not contain a line break"},
		{"resend key only line break", map[string]string{ResendAPIKeyEnv: "\r\n", MailFromEnv: "conveyor@example.test"}, "CONVEYOR_RESEND_API_KEY must not contain a line break"},
		{"mail sender trailing line break", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "conveyor@example.test\n"}, "CONVEYOR_MAIL_FROM must not contain a line break"},
		{"mail sender only line break", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "\n", SMTPFromEnv: "smtp@example.test"}, "CONVEYOR_MAIL_FROM must not contain a line break"},
		{"legacy sender leading line break", map[string]string{SMTPHostEnv: "smtp.example.test", SMTPFromEnv: "\rconveyor@example.test"}, "CONVEYOR_SMTP_FROM must not contain a line break"},
		{"reply-to only line break", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "conveyor@example.test", MailReplyToEnv: "\r\n"}, "CONVEYOR_MAIL_REPLY_TO must not contain a line break"},
		{"resend base bare query marker", map[string]string{ResendAPIKeyEnv: testResendKey, MailFromEnv: "conveyor@example.test", ResendBaseURLEnv: "https://api.resend.com/api?"}, "CONVEYOR_RESEND_BASE_URL must be an https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mailConfigFromLookup(lookup(tc.env))
			if err == nil {
				t.Fatalf("config=%s, want error containing %q", got.debug(), tc.want)
			}
			message := err.Error()
			if !strings.Contains(message, tc.want) || !strings.HasPrefix(message, "mail settings: ") {
				t.Fatalf("error=%q, want %q", message, tc.want)
			}
			for _, secret := range []string{testResendKey, testSMTPPassword, testSMTPUser, "not-an-address", "opportunistic", "sendgrid", "submission", "smtp.example.test", "re_part", "ключ"} {
				if strings.Contains(message, secret) {
					t.Fatalf("error %q echoes the value %q", message, secret)
				}
			}
			if !reflect.DeepEqual(got, MailConfig{}) {
				t.Fatalf("refusal returned a partial config %s", got.debug())
			}
		})
	}
}

// TestMailConfigEnvironmentAndFormatting reads the real process environment
// and proves that printing or encoding the result drops every secret
// (AC-1.5, AC-4.1).
func TestMailConfigEnvironmentAndFormatting(t *testing.T) {
	for _, name := range []string{MailProviderEnv, MailFromEnv, MailReplyToEnv, ResendAPIKeyEnv, ResendBaseURLEnv, SMTPHostEnv, SMTPPortEnv, SMTPUsernameEnv, SMTPPasswordEnv, SMTPFromEnv, SMTPTLSEnv} {
		t.Setenv(name, "")
	}
	t.Setenv(SMTPHostEnv, "smtp.example.test")
	t.Setenv(SMTPFromEnv, "Conveyor <conveyor@example.test>")
	t.Setenv(SMTPUsernameEnv, testSMTPUser)
	t.Setenv(SMTPPasswordEnv, testSMTPPassword)
	cfg, err := MailConfigFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != MailProviderSMTP || cfg.SMTP.Password != testSMTPPassword || !cfg.Enabled() {
		t.Fatalf("config=%s", cfg.debug())
	}
	if got := cfg.String(); got != "mail delivery: provider=smtp from=Conveyor <conveyor@example.test>" {
		t.Fatalf("String=%q", got)
	}
	if got := (MailConfig{Provider: MailProviderNone}).String(); got != "mail delivery: disabled" {
		t.Fatalf("disabled String=%q", got)
	}
	resend := MailConfig{Provider: MailProviderResend, From: "conveyor@example.test", Resend: ResendMailConfig{APIKey: testResendKey, BaseURL: DefaultResendBaseURL}}
	for _, value := range []MailConfig{cfg, resend} {
		encodedJSON, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		encodedYAML, err := yaml.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{fmt.Sprint(value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value), string(encodedJSON), string(encodedYAML)} {
			for _, secret := range []string{testResendKey, testSMTPPassword, testSMTPUser} {
				if strings.Contains(text, secret) {
					t.Fatalf("formatted config carries a secret: %s", text)
				}
			}
		}
	}
}

// TestMailConfigStaysOutOfPersistedConfig proves that no persisted
// configuration type has a field of a mail configuration type (AC-1.5).
func TestMailConfigStaysOutOfPersistedConfig(t *testing.T) {
	mailTypes := map[reflect.Type]bool{reflect.TypeOf(MailConfig{}): true, reflect.TypeOf(ResendMailConfig{}): true, reflect.TypeOf(SMTPMailConfig{}): true}
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type, string)
	walk = func(typ reflect.Type, path string) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if mailTypes[typ] {
			t.Fatalf("%s holds the mail configuration type %s", path, typ)
		}
		if typ.Kind() != reflect.Struct || seen[typ] {
			return
		}
		seen[typ] = true
		for index := 0; index < typ.NumField(); index++ {
			field := typ.Field(index)
			walk(field.Type, path+"."+field.Name)
		}
	}
	walk(reflect.TypeOf(Config{}), "Config")
	walk(reflect.TypeOf(WorkspaceDocument{}), "WorkspaceDocument")
	walk(reflect.TypeOf(InvitationDelivery{}), "InvitationDelivery")
}
