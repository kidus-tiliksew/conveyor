package mailer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

// Shared message validation, classification helpers, and construction
// (component-email-delivery invariants 6 and 7; req-outbound-email AC-2.2,
// AC-2.3). No test reaches a live provider or holds a real credential.

const (
	fakeAPIKey   = "re_fake_api_key_never_shown"
	fakeUser     = "fake-smtp-user-never-shown"
	fakePassword = "fake-smtp-password-never-shown"
	fakeLink     = "https://conveyor.example/sign-in#token=cv_signin_fake_never_shown"
)

func sampleMessage() Message {
	return Message{To: "invitee@example.test", Subject: "Sign in to Conveyor", Text: "Use this link: " + fakeLink}
}

// countingListener counts accepted connections and answers nothing, so a
// sender that reaches the network is seen.
func countingListener(t *testing.T) (string, int, *atomic.Int64) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("opening the counting listener failed")
	}
	t.Cleanup(func() { listener.Close() })
	var accepted atomic.Int64
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conn.Close()
		}
	}()
	address := listener.Addr().(*net.TCPAddr)
	return address.IP.String(), address.Port, &accepted
}

// TestInvalidMessagesStopBeforeNetworkIO proves that both drivers refuse an
// invalid message as a permanent failure before they dial or post.
func TestInvalidMessagesStopBeforeNetworkIO(t *testing.T) {
	var posts atomic.Int64
	resendServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(resendServer.Close)
	resend, err := NewResend(ResendConfig{APIKey: fakeAPIKey, BaseURL: resendServer.URL, From: "conveyor@example.test", TLSConfig: resendServer.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal("NewResend refused the fixture endpoint")
	}
	host, port, dials := countingListener(t)
	smtpSender, err := NewSMTP(SMTPConfig{Host: host, Port: port, From: "conveyor@example.test", TLS: config.SMTPTLSNone})
	if err != nil {
		t.Fatal("NewSMTP refused the fixture relay")
	}
	with := func(edit func(*Message)) Message {
		msg := sampleMessage()
		edit(&msg)
		return msg
	}
	cases := []struct {
		name   string
		msg    Message
		reason string
	}{
		{"no recipient", with(func(m *Message) { m.To = " " }), "the message has no recipient"},
		{"recipient list", with(func(m *Message) { m.To = "a@example.test, b@example.test" }), "the recipient is not one valid email address"},
		{"recipient injection", with(func(m *Message) { m.To = "a@example.test\r\nBcc: b@example.test" }), "the recipient contains a line break"},
		{"recipient trailing LF", with(func(m *Message) { m.To = "a@example.test\n" }), "the recipient contains a line break"},
		{"recipient leading CR", with(func(m *Message) { m.To = "\ra@example.test" }), "the recipient contains a line break"},
		{"recipient only line breaks", with(func(m *Message) { m.To = "\r\n" }), "the recipient contains a line break"},
		{"recipient not an address", with(func(m *Message) { m.To = "not an address" }), "the recipient is not one valid email address"},
		{"no subject", with(func(m *Message) { m.Subject = "" }), "the message has no subject"},
		{"subject CR", with(func(m *Message) { m.Subject = "Hello\rBcc: b@example.test" }), "the subject contains a line break"},
		{"subject LF", with(func(m *Message) { m.Subject = "Hello\nBcc: b@example.test" }), "the subject contains a line break"},
		{"no text", with(func(m *Message) { m.Text = "  " }), "the message has no plain-text body"},
		{"reply-to injection", with(func(m *Message) { m.ReplyTo = "r@example.test\nBcc: b@example.test" }), "the reply-to address contains a line break"},
		{"reply-to trailing CRLF", with(func(m *Message) { m.ReplyTo = "r@example.test\r\n" }), "the reply-to address contains a line break"},
		{"reply-to only line breaks", with(func(m *Message) { m.ReplyTo = "\n" }), "the reply-to address contains a line break"},
		{"subject only line break", with(func(m *Message) { m.Subject = "\n" }), "the subject contains a line break"},
		{"reply-to invalid", with(func(m *Message) { m.ReplyTo = "nobody" }), "the reply-to address is not one valid email address"},
		{"header name with colon", with(func(m *Message) { m.Headers = map[string]string{"X-Bad:Name": "v"} }), "a custom header has an invalid name"},
		{"header name with space", with(func(m *Message) { m.Headers = map[string]string{"X Bad": "v"} }), "a custom header has an invalid name"},
		{"header name with LF", with(func(m *Message) { m.Headers = map[string]string{"X-Bad\n": "v"} }), "a custom header has an invalid name"},
		{"header value CR", with(func(m *Message) { m.Headers = map[string]string{"X-Note": "v\r\nBcc: b@example.test"} }), "a custom header value contains a line break"},
		{"idempotency key LF", with(func(m *Message) { m.IdempotencyKey = "key\nX: y" }), "the idempotency key contains a line break"},
		{"bad message ID", with(func(m *Message) { m.Headers = map[string]string{"Message-ID": "no-brackets@example.test"} }), "the custom Message-ID header is not one valid message ID"},
		{"message ID with space", with(func(m *Message) { m.Headers = map[string]string{"message-id": "<a b@example.test>"} }), "the custom Message-ID header is not one valid message ID"},
		{"two message IDs", with(func(m *Message) {
			m.Headers = map[string]string{"Message-ID": "<a@example.test>", "message-id": "<b@example.test>"}
		}), "the message has more than one Message-ID header"},
	}
	for _, reserved := range []string{"From", "to", "CC", "Bcc", "subject", "DATE", "Content-Type"} {
		cases = append(cases, struct {
			name   string
			msg    Message
			reason string
		}{"reserved " + reserved, with(func(m *Message) { m.Headers = map[string]string{reserved: "x@example.test"} }), "a custom header overrides a reserved header"})
	}
	for _, sender := range []struct {
		provider string
		sender   Sender
	}{{ProviderResend, resend}, {ProviderSMTP, smtpSender}} {
		for _, tc := range cases {
			t.Run(sender.provider+"/"+tc.name, func(t *testing.T) {
				receipt, err := sender.sender.Send(t.Context(), tc.msg)
				if err == nil || receipt != (Receipt{}) {
					t.Fatalf("%s, %s", receiptLabel(receipt), errLabel(err))
				}
				var sendErr *SendError
				if !errors.As(err, &sendErr) || sendErr.Reason != tc.reason || !IsPermanent(err) || IsTransient(err) {
					t.Fatalf("%s, want permanent %q", errLabel(err), tc.reason)
				}
				if provider, ok := ErrorProvider(err); !ok || provider != sender.provider {
					t.Fatalf("provider=%q ok=%v", providerLabel(provider), ok)
				}
			})
		}
	}
	if posts.Load() != 0 || dials.Load() != 0 {
		t.Fatalf("invalid messages reached the network: posts=%d dials=%d", posts.Load(), dials.Load())
	}
}

func TestClassificationHelpers(t *testing.T) {
	transient := &SendError{Provider: ProviderResend, Class: Transient, Reason: "the provider limited the request rate", HTTPStatus: 429, retryAfter: 7 * time.Second, hasRetryAfter: true}
	permanent := &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the SMTP server refused a command", SMTPCode: 535}
	wrappedTransient := fmt.Errorf("job: %w", fmt.Errorf("send: %w", transient))
	wrappedPermanent := fmt.Errorf("job: %w", permanent)
	for _, tc := range []struct {
		name                 string
		err                  error
		transient, permanent bool
		provider             string
		retry                time.Duration
		hasRetry             bool
	}{
		{"nil", nil, false, false, "", 0, false},
		{"unrelated", errors.New("boom"), false, false, "", 0, false},
		{"context", context.DeadlineExceeded, false, false, "", 0, false},
		{"transient", transient, true, false, ProviderResend, 7 * time.Second, true},
		{"wrapped transient", wrappedTransient, true, false, ProviderResend, 7 * time.Second, true},
		{"permanent", permanent, false, true, ProviderSMTP, 0, false},
		{"wrapped permanent", wrappedPermanent, false, true, ProviderSMTP, 0, false},
		{"transient without delay", &SendError{Provider: ProviderResend, Class: Transient, HTTPStatus: 503}, true, false, ProviderResend, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransient(tc.err); got != tc.transient {
				t.Fatalf("IsTransient=%v", got)
			}
			if got := IsPermanent(tc.err); got != tc.permanent {
				t.Fatalf("IsPermanent=%v", got)
			}
			provider, ok := ErrorProvider(tc.err)
			if provider != tc.provider || ok != (tc.provider != "") {
				t.Fatalf("ErrorProvider=%q,%v", providerLabel(provider), ok)
			}
			retry, hasRetry := RetryAfter(tc.err)
			if retry != tc.retry || hasRetry != tc.hasRetry {
				t.Fatalf("RetryAfter=%v,%v", retry, hasRetry)
			}
		})
	}
	if got := permanent.Error(); got != "smtp mail delivery failed, permanent: the SMTP server refused a command (SMTP 535)" {
		t.Fatal("Error does not give the expected fixed text")
	}
	if got := transient.Error(); got != "resend mail delivery failed, transient: the provider limited the request rate (HTTP 429)" {
		t.Fatal("Error does not give the expected fixed text")
	}
	timedOut := contextFailure(ProviderSMTP, context.DeadlineExceeded)
	if !errors.Is(timedOut, context.DeadlineExceeded) || !IsTransient(timedOut) || errors.Unwrap(permanent) != nil {
		t.Fatalf("context failure: %s", errLabel(timedOut))
	}
}

// TestNewSelectsDriverAndDisabledIsNilInterface proves that disabled mail is
// a nil Sender interface, not a typed nil.
func TestNewSelectsDriverAndDisabledIsNilInterface(t *testing.T) {
	for _, cfg := range []config.MailConfig{{}, {Provider: config.MailProviderNone}} {
		sender, err := New(cfg)
		if err != nil || sender != nil {
			t.Fatalf("disabled sender built=%v, error returned=%v", sender != nil, err != nil)
		}
	}
	resend, err := New(config.MailConfig{Provider: config.MailProviderResend, From: "conveyor@example.test", Resend: config.ResendMailConfig{APIKey: fakeAPIKey, BaseURL: config.DefaultResendBaseURL}})
	if err != nil {
		t.Fatal("New refused the Resend configuration")
	}
	if _, ok := resend.(*resendSender); !ok {
		t.Fatal("New did not build the Resend sender")
	}
	smtp, err := New(config.MailConfig{Provider: config.MailProviderSMTP, From: "conveyor@example.test", SMTP: config.SMTPMailConfig{Host: "smtp.example.test", Port: 587}})
	if err != nil {
		t.Fatal("New refused the SMTP configuration")
	}
	if _, ok := smtp.(*smtpSender); !ok {
		t.Fatal("New did not build the SMTP sender")
	}
	if _, err := New(config.MailConfig{Provider: "sendgrid"}); err == nil {
		t.Fatal("unknown provider built a sender")
	}
	if _, err := NewResend(ResendConfig{BaseURL: config.DefaultResendBaseURL, From: "conveyor@example.test"}); err == nil || strings.Contains(err.Error(), fakeAPIKey) {
		t.Fatalf("resend without key: refused=%v", err != nil)
	}
	if _, err := NewSMTP(SMTPConfig{Host: "smtp.example.test", From: "conveyor@example.test", TLS: "opportunistic"}); err == nil {
		t.Fatal("unknown TLS mode built a sender")
	}
}

// TestLineBreakReplyToNeverSelectsDefault proves that a Reply-To made only of
// line breaks, or with one at an edge, is refused rather than trimmed away to
// the configured default (component-email-delivery invariant 6).
func TestLineBreakReplyToNeverSelectsDefault(t *testing.T) {
	for index, replyTo := range []string{"\n", "\r\n", " \r", "own@example.test\n", "\rown@example.test"} {
		msg := sampleMessage()
		msg.ReplyTo = replyTo
		_, err := validate(ProviderSMTP, msg, "default@example.test")
		var sendErr *SendError
		if !errors.As(err, &sendErr) || sendErr.Reason != "the reply-to address contains a line break" || !IsPermanent(err) {
			t.Fatalf("reply-to case %d: %s", index, errLabel(err))
		}
	}
	msg := sampleMessage()
	msg.ReplyTo = "  "
	valid, err := validate(ProviderSMTP, msg, "default@example.test")
	if err != nil || valid.ReplyTo != "default@example.test" {
		t.Fatalf("blank reply-to: default selected=%v, %s", valid.ReplyTo == "default@example.test", errLabel(err))
	}
}

// errLabel describes an error by its class fields only. It never prints the
// error text, so a failure message cannot print a credential, a sign-in link,
// or provider text.
func errLabel(err error) string {
	if err == nil {
		return "no error"
	}
	var sendErr *SendError
	if !errors.As(err, &sendErr) {
		return "an unclassified error"
	}
	label := fmt.Sprintf("%s %s error (HTTP %d, SMTP %d)", providerLabel(sendErr.Provider), classLabel(sendErr.Class), sendErr.HTTPStatus, sendErr.SMTPCode)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		label += " after the deadline"
	case errors.Is(err, context.Canceled):
		label += " after cancellation"
	}
	return label
}

// receiptLabel describes a receipt without its message ID.
func receiptLabel(receipt Receipt) string {
	return fmt.Sprintf("receipt from %q with message ID set=%v", providerLabel(receipt.Provider), receipt.MessageID != "")
}

// providerLabel names a provider from its closed set and labels any other
// value unknown.
func providerLabel(provider string) string {
	switch provider {
	case ProviderResend, ProviderSMTP, "":
		return provider
	}
	return "unknown"
}

// classLabel names a retry class from its closed set and labels any other
// value unknown.
func classLabel(class Class) string {
	switch class {
	case Transient, Permanent, "":
		return string(class)
	}
	return "unknown"
}
