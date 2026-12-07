package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/mailer"
)

// POST /v1/mail/test on the real router over a volatile backend
// (req-outbound-email AC-4.2; component-email-delivery invariant 9;
// DEC-75). The deployment owner sends one test message. Every other signed-in
// caller gets the uniform 404 before the handler reads the body or the
// sender. No test reaches a mail provider.

const mailTestBody = `{"to":"probe@example.test"}`

func TestMailTestRouteAdmission(t *testing.T) {
	t.Run("inadmissible credentials get 401", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		sender := &fakeMailSender{refuse: t}
		h.server.MailSender = sender
		for name, request := range map[string]instanceRequest{
			"missing":       {},
			"invalid":       {bearer: "not-a-credential"},
			"retired agent": {bearer: h.agent},
			"worker":        {bearer: h.worker},
		} {
			for index, body := range []string{mailTestBody, "{"} {
				request.method, request.path, request.body = http.MethodPost, "/v1/mail/test", body
				if response := h.do(request); response.Code != http.StatusUnauthorized {
					t.Fatalf("%s body %d: %s", name, index, routeLabel(response))
				}
			}
		}
	})
	t.Run("failed session proof gets 403", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		h.server.MailSender = &fakeMailSender{refuse: t}
		for proof, headers := range map[string]map[string]string{
			"missing CSRF":   {"Origin": "http://example.com"},
			"foreign origin": {"X-Conveyor-CSRF": "1", "Origin": "http://attacker.test"},
		} {
			if response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/mail/test", body: mailTestBody, session: h.session, headers: headers}); response.Code != http.StatusForbidden {
				t.Fatalf("owner session %s: %s", proof, routeLabel(response))
			}
		}
	})
	t.Run("signed-in non-owners get the uniform 404 with mail on or off", func(t *testing.T) {
		for _, enabled := range []bool{true, false} {
			h := newInstanceAdminHarness(t)
			if enabled {
				h.server.MailSender = &fakeMailSender{refuse: t}
			}
			for _, name := range append(append([]string{}, creatorNames...), lowerRoleNames...) {
				for _, credential := range []string{"pat", "session"} {
					for index, body := range []string{mailTestBody, "{", `{"to":"not-an-address"}`} {
						request := h.asCredential(name, credential, instanceRequest{method: http.MethodPost, path: "/v1/mail/test", body: body})
						if response := h.do(request); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
							t.Fatalf("enabled=%v %s %s body %d: %s", enabled, name, credential, index, routeLabel(response))
						}
					}
				}
			}
		}
	})
}

func TestMailTestRouteOwnerOutcomes(t *testing.T) {
	t.Run("disabled mail answers mail_not_configured", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		for _, credential := range []string{"pat", "session"} {
			response := h.do(h.asCredential("owner", credential, instanceRequest{method: http.MethodPost, path: "/v1/mail/test", body: mailTestBody}))
			var body map[string]string
			if response.Code != http.StatusBadRequest || json.Unmarshal(response.Body.Bytes(), &body) != nil || body["error"] != "mail_not_configured" || body["message"] == "" {
				t.Fatalf("%s: %s", credential, routeLabel(response))
			}
		}
	})
	t.Run("invalid input answers validation_failed without a send", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		h.server.MailSender = &fakeMailSender{refuse: t}
		for index, body := range []string{
			"", "{", `[]`, `{"to":""}`, `{"to":"not-an-address"}`, `{"to":"a@example.test, b@example.test"}`,
			`{"to":"Name <a@example.test>"}`, `{"to":"a@example.test\r\nBcc: b@example.test"}`,
			`{"to":"a@example.test","subject":"extra"}`, `{"to":"a@example.test\n"}`, `{"to":"\r\na@example.test"}`,
			// Trailing data after one valid object never reaches the sender.
			`{"to":"probe@example.test"}garbage`, `{"to":"probe@example.test"}{"to":"other@example.test"}`,
			`{"to":"probe@example.test"} []`,
		} {
			response := h.do(h.asCredential("owner", "pat", instanceRequest{method: http.MethodPost, path: "/v1/mail/test", body: body}))
			if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), `"error":"validation_failed"`) || !strings.Contains(response.Body.String(), `"field":"to"`) {
				t.Fatalf("invalid body %d: %s", index, routeLabel(response))
			}
		}
	})
	t.Run("oversized bodies answer 413 without a send", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		h.server.MailSender = &fakeMailSender{refuse: t}
		bodies := []string{
			`{"to":"probe@example.test"}` + strings.Repeat(" ", maxMailTestBody),
			`{"to":"` + strings.Repeat("a", maxMailTestBody) + `@example.test"}`,
		}
		for index, body := range bodies {
			for _, declared := range []bool{true, false} {
				request := httptest.NewRequest(http.MethodPost, "/v1/mail/test", strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Authorization", "Bearer "+h.ownerPAT)
				if !declared {
					// An unknown length is refused once the read passes the
					// bound.
					request.ContentLength = -1
					request.Body = io.NopCloser(io.MultiReader(strings.NewReader(body)))
				}
				response := httptest.NewRecorder()
				h.server.Handler().ServeHTTP(response, request)
				var answer map[string]string
				if response.Code != http.StatusRequestEntityTooLarge || json.Unmarshal(response.Body.Bytes(), &answer) != nil || answer["error"] != "body_too_large" {
					t.Fatalf("body %d declared=%v: %s", index, declared, routeLabel(response))
				}
			}
		}
	})
	t.Run("success reports the provider and message ID", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		sender := &fakeMailSender{receipt: mailer.Receipt{Provider: mailer.ProviderResend, MessageID: "re_test_42"}}
		h.server.MailSender = sender
		for _, credential := range []string{"pat", "session"} {
			response := h.do(h.asCredential("owner", credential, instanceRequest{method: http.MethodPost, path: "/v1/mail/test", body: " {\"to\":\" probe@example.test \"} \n"}))
			if response.Code != http.StatusOK || response.Body.String() != "{\"message_id\":\"re_test_42\",\"provider\":\"resend\"}\n" {
				t.Fatalf("%s: %s, want the exact receipt body", credential, routeLabel(response))
			}
		}
		sent := sender.sent()
		if len(sent) != 2 || sent[0].To != "probe@example.test" || sent[0].Subject != "Conveyor test email" || sent[0].Text == "" || sent[0].HTML != "" {
			t.Fatalf("sent %d messages, want 2 fixed test messages to the requested address", len(sent))
		}
	})
	t.Run("failures report the class and a safe reason", func(t *testing.T) {
		transient := &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Transient, Reason: "the SMTP server refused a command", SMTPCode: 451}
		permanent := &mailer.SendError{Provider: mailer.ProviderResend, Class: mailer.Permanent, Reason: "the provider refused the credentials", HTTPStatus: 401}
		for _, tc := range []struct {
			name, class, message string
			err                  error
		}{
			{"transient", "transient", transient.Error(), transient},
			{"wrapped permanent", "permanent", permanent.Error(), errors.Join(errors.New("context re_secret_key"), permanent)},
			{"unclassified", "permanent", "mail delivery failed for a reason that is not classified", errors.New("535 auth failed for user secret-user password hunter2")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newInstanceAdminHarness(t)
				h.server.MailSender = &fakeMailSender{err: tc.err}
				response := h.do(h.asCredential("owner", "pat", instanceRequest{method: http.MethodPost, path: "/v1/mail/test", body: mailTestBody}))
				var body map[string]string
				if response.Code != http.StatusBadGateway || json.Unmarshal(response.Body.Bytes(), &body) != nil {
					t.Fatal(routeLabel(response))
				}
				if len(body) != 3 || body["error"] != "mail_delivery_failed" || body["classification"] != tc.class || body["message"] != tc.message {
					t.Fatalf("502 body has %d fields, expected error=%v, expected classification=%v, expected message=%v", len(body), body["error"] == "mail_delivery_failed", body["classification"] == tc.class, body["message"] == tc.message)
				}
				for index, secret := range []string{"re_secret_key", "secret-user", "hunter2", "probe@example.test"} {
					if strings.Contains(response.Body.String(), secret) {
						t.Fatalf("the response carries test value %d", index)
					}
				}
			})
		}
	})
}

// routeLabel describes a response by its status and a known error code only.
// It never prints the body, so a failure message cannot print a credential,
// a sign-in link, or provider text.
func routeLabel(response *httptest.ResponseRecorder) string {
	var body struct {
		Error string `json:"error"`
	}
	code := "no JSON error code"
	if json.Unmarshal(response.Body.Bytes(), &body) == nil && body.Error != "" {
		code = "unrecognized error code"
		switch body.Error {
		case "workspace_not_found", "mail_not_configured", "validation_failed", "body_too_large", "mail_delivery_failed":
			code = "error code " + body.Error
		}
	}
	return fmt.Sprintf("status %d, %s", response.Code, code)
}
