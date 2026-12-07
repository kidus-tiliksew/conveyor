package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
)

// conveyord mail startup (req-outbound-email AC-1.1 to AC-1.4, AC-4.1;
// component-email-delivery invariants 2 and 3; component-runtime). No test
// dials a mail provider: building a sender makes no network call.

const (
	startupResendKey = "re_startup_key_never_logged"
	startupSMTPUser  = "startup-smtp-user-never-logged"
	startupSMTPPass  = "startup-smtp-pass-never-logged"
)

var mailEnvironment = []string{
	config.MailProviderEnv, config.MailFromEnv, config.MailReplyToEnv, config.ResendAPIKeyEnv, config.ResendBaseURLEnv,
	config.SMTPHostEnv, config.SMTPPortEnv, config.SMTPUsernameEnv, config.SMTPPasswordEnv, config.SMTPFromEnv, config.SMTPTLSEnv,
}

func setMailEnvironment(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range mailEnvironment {
		t.Setenv(name, env[name])
	}
}

func TestConveyordMailStartupStatusLine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		line    string
		enabled bool
	}{
		{"nothing set", map[string]string{}, "mail delivery: disabled", false},
		{"explicit none with provider settings", map[string]string{config.MailProviderEnv: "none", config.ResendAPIKeyEnv: startupResendKey, config.SMTPHostEnv: "smtp.example.test", config.SMTPPasswordEnv: startupSMTPPass}, "mail delivery: disabled", false},
		{"resend", map[string]string{config.ResendAPIKeyEnv: startupResendKey, config.MailFromEnv: "conveyor@example.test"}, "mail delivery: provider=resend from=conveyor@example.test", true},
		{"smtp with credentials", map[string]string{
			config.SMTPHostEnv: "smtp.example.test", config.SMTPFromEnv: "Conveyor <conveyor@example.test>",
			config.SMTPUsernameEnv: startupSMTPUser, config.SMTPPasswordEnv: startupSMTPPass,
		}, "mail delivery: provider=smtp from=Conveyor <conveyor@example.test>", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMailEnvironment(t, tc.env)
			var lines []string
			sender, err := resolveConveyordMailSender(func(format string, args ...any) {
				lines = append(lines, fmt.Sprintf(format, args...))
			})
			if err != nil {
				t.Fatal("startup refused a valid mail configuration")
			}
			if len(lines) != 1 || lines[0] != tc.line {
				t.Fatalf("startup logged %d status lines, want exactly the expected one", len(lines))
			}
			for index, secret := range []string{startupResendKey, startupSMTPUser, startupSMTPPass} {
				if strings.Contains(lines[0], secret) {
					t.Fatalf("the status line carries test secret %d", index)
				}
			}
			// The daemon injects this value as the server's sender. Disabled
			// mail stays a nil interface, so the server reports no mail.
			server := httpapi.NewServer(nil)
			server.MailSender = sender
			if (sender != nil) != tc.enabled || server.MailConfigured() != tc.enabled {
				t.Fatalf("sender present=%v configured=%v, want enabled=%v", sender != nil, server.MailConfigured(), tc.enabled)
			}
		})
	}
}

func TestConveyordMailStartupRefusesBadSettings(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"both providers detected", map[string]string{config.ResendAPIKeyEnv: startupResendKey, config.SMTPHostEnv: "smtp.example.test", config.MailFromEnv: "conveyor@example.test", config.SMTPPasswordEnv: startupSMTPPass}, "are both set"},
		{"unknown provider", map[string]string{config.MailProviderEnv: "postmark", config.ResendAPIKeyEnv: startupResendKey}, "CONVEYOR_MAIL_PROVIDER must be resend, smtp, or none"},
		{"resend without sender", map[string]string{config.MailProviderEnv: "resend", config.ResendAPIKeyEnv: startupResendKey}, "needs CONVEYOR_MAIL_FROM or CONVEYOR_SMTP_FROM"},
		{"smtp host without sender", map[string]string{config.SMTPHostEnv: "smtp.example.test", config.SMTPUsernameEnv: startupSMTPUser, config.SMTPPasswordEnv: startupSMTPPass}, "needs CONVEYOR_MAIL_FROM or CONVEYOR_SMTP_FROM"},
		{"invalid TLS mode", map[string]string{config.SMTPHostEnv: "smtp.example.test", config.SMTPFromEnv: "conveyor@example.test", config.SMTPTLSEnv: "maybe", config.SMTPPasswordEnv: startupSMTPPass}, "CONVEYOR_SMTP_TLS must be starttls, implicit, or none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMailEnvironment(t, tc.env)
			var lines []string
			sender, err := resolveConveyordMailSender(func(format string, args ...any) {
				lines = append(lines, fmt.Sprintf(format, args...))
			})
			if err == nil || sender != nil || len(lines) != 0 {
				t.Fatalf("sender built=%v, error returned=%v, status lines=%d", sender != nil, err != nil, len(lines))
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the startup error lacks the expected text %q", tc.want)
			}
			for index, secret := range []string{startupResendKey, startupSMTPUser, startupSMTPPass, "postmark", "maybe"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("the startup error repeats test value %d", index)
				}
			}
		})
	}
}
