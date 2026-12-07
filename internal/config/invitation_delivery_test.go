package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestInvitationDeliveryIsProcessOnly keeps the public URL contract after the
// SMTP settings moved to MailConfig: the loader trims the trailing slash, and
// no mail setting or secret enters the invitation type
// (component-identity-membership invariant 26; component-email-delivery).
func TestInvitationDeliveryIsProcessOnly(t *testing.T) {
	t.Setenv(SMTPHostEnv, "smtp.example")
	t.Setenv(SMTPUsernameEnv, "mailer")
	t.Setenv(SMTPPasswordEnv, "super-secret")
	t.Setenv(SMTPFromEnv, "Conveyor <conveyor@example.test>")
	t.Setenv(PublicURLEnv, " https://conveyor.example/ ")
	got := InvitationDeliveryFromEnvironment()
	if got.PublicURL != "https://conveyor.example" {
		t.Fatal("the public URL was not trimmed and normalized")
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal("the invitation delivery settings do not encode as JSON")
	}
	if strings.Contains(string(encoded), "super-secret") || strings.Contains(string(encoded), "smtp.example") {
		t.Fatal("the invitation delivery settings carry a mail setting")
	}
	if _, err := MarshalWorkspaceDocument(&Config{}); err != nil {
		t.Fatal("an empty workspace document does not encode")
	}
}
