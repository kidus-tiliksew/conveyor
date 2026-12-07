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
		t.Fatalf("delivery=%+v", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "super-secret") || strings.Contains(string(encoded), "smtp.example") {
		t.Fatalf("invitation delivery carries mail settings: %s", encoded)
	}
	if _, err := MarshalWorkspaceDocument(&Config{}); err != nil {
		t.Fatal(err)
	}
}
