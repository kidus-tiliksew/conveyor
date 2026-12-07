// Package mailer is Conveyor's outbound email transport
// (component-email-delivery; DEC-160). It offers one Sender with two drivers:
// Resend over HTTPS with net/http, and SMTP through
// github.com/wneessen/go-mail. Every driver validates a message before any
// network I/O, and every send failure is a classified *SendError whose text
// names no credential, recipient, message content, request URL, or provider
// reply (req-outbound-email REQ-2).
package mailer

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

// Sender sends one message synchronously. The daemon builds one Sender from
// the process environment. Disabled mail is a nil Sender interface, never a
// typed nil or a sender that does nothing.
type Sender interface {
	Send(ctx context.Context, msg Message) (Receipt, error)
}

// Message is one outbound email (component-email-delivery, Public
// surfaces). To, Subject, and Text are required. ReplyTo falls back to the
// configured CONVEYOR_MAIL_REPLY_TO. Headers holds safe custom headers such
// as In-Reply-To, References, and Message-ID. The Resend driver passes
// IdempotencyKey through unchanged. SMTP promises no deduplication.
type Message struct {
	To             string
	Subject        string
	Text           string
	HTML           string
	ReplyTo        string
	Headers        map[string]string
	IdempotencyKey string
}

// Receipt names the provider that accepted a message and its ID: the
// Resend email ID, or the RFC 5322 Message-ID for SMTP. Callers read it only
// after a successful send.
type Receipt struct {
	Provider  string
	MessageID string
}

// Provider labels.
const (
	ProviderResend = config.MailProviderResend
	ProviderSMTP   = config.MailProviderSMTP
)

// Class is the retry class of a send failure (component-email-delivery
// invariant 7).
type Class string

const (
	// Transient failures can succeed later: network errors, timeouts,
	// HTTP 429 and 5xx, and SMTP 4xx replies.
	Transient Class = "transient"
	// Permanent failures will fail again: invalid input, HTTP 4xx other
	// than 429, SMTP 5xx replies, and refused authentication.
	Permanent Class = "permanent"
)

// SendError is a classified send failure. Its text is a fixed reason with
// the provider and, when present, the HTTP status or SMTP reply code. It
// never holds a credential, an address, message content, a sign-in link, a
// request URL, or provider reply text (req-outbound-email AC-2.3).
type SendError struct {
	Provider string
	Class    Class
	// Reason is a fixed description of the failure.
	Reason string
	// HTTPStatus is the Resend response status, or 0.
	HTTPStatus int
	// SMTPCode is the SMTP reply code, or 0.
	SMTPCode int

	retryAfter    time.Duration
	hasRetryAfter bool
	// ctxErr keeps context.Canceled or context.DeadlineExceeded reachable
	// through errors.Is. No other cause is kept, so no provider text can
	// leak through Unwrap.
	ctxErr error
}

func (e *SendError) Error() string {
	var detail string
	switch {
	case e.HTTPStatus != 0:
		detail = fmt.Sprintf(" (HTTP %d)", e.HTTPStatus)
	case e.SMTPCode != 0:
		detail = fmt.Sprintf(" (SMTP %d)", e.SMTPCode)
	}
	return fmt.Sprintf("%s mail delivery failed, %s: %s%s", e.Provider, e.Class, e.Reason, detail)
}

// Unwrap exposes only a context error.
func (e *SendError) Unwrap() error { return e.ctxErr }

// IsTransient reports whether err, or an error it wraps, is a transient
// send failure. It is false for nil and for an unclassified error.
func IsTransient(err error) bool {
	var sendErr *SendError
	return errors.As(err, &sendErr) && sendErr.Class == Transient
}

// IsPermanent reports whether err, or an error it wraps, is a permanent
// send failure. It is false for nil and for an unclassified error.
func IsPermanent(err error) bool {
	var sendErr *SendError
	return errors.As(err, &sendErr) && sendErr.Class == Permanent
}

// RetryAfter returns the usable delay of an HTTP 429 Retry-After header
// through wrapping: a delay of 1 second or more. It does not cap the delay. False means the caller uses
// its normal backoff.
func RetryAfter(err error) (time.Duration, bool) {
	var sendErr *SendError
	if !errors.As(err, &sendErr) || !sendErr.hasRetryAfter {
		return 0, false
	}
	return sendErr.retryAfter, true
}

// ErrorProvider returns the provider label of a classified send failure,
// also when no receipt exists.
func ErrorProvider(err error) (string, bool) {
	var sendErr *SendError
	if !errors.As(err, &sendErr) || sendErr.Provider == "" {
		return "", false
	}
	return sendErr.Provider, true
}

// New builds the configured Sender. It returns a nil interface when mail is
// disabled.
func New(cfg config.MailConfig) (Sender, error) {
	switch cfg.Provider {
	case config.MailProviderResend:
		return NewResend(ResendConfig{APIKey: cfg.Resend.APIKey, BaseURL: cfg.Resend.BaseURL, From: cfg.From, ReplyTo: cfg.ReplyTo})
	case config.MailProviderSMTP:
		return NewSMTP(SMTPConfig{
			Host: cfg.SMTP.Host, Port: cfg.SMTP.Port, Username: cfg.SMTP.Username, Password: cfg.SMTP.Password,
			TLS: cfg.SMTP.TLS, From: cfg.From, ReplyTo: cfg.ReplyTo,
		})
	case config.MailProviderNone, "":
		return nil, nil
	default:
		return nil, errors.New("mail settings: the mail provider is not known")
	}
}

// reservedHeaders are the headers a custom header must not override
// (component-email-delivery invariant 6). Keys are lower case.
var reservedHeaders = map[string]bool{
	"from": true, "to": true, "cc": true, "bcc": true, "subject": true, "date": true, "content-type": true,
}

// validMessage is a validated message: the configured reply-to applies when
// the message names none, and a supplied Message-ID is held apart from the
// other headers.
type validMessage struct {
	Message
	messageID string
}

// validate checks msg before any network I/O. Every refusal is a permanent
// SendError with a fixed reason (component-email-delivery invariant 6).
func validate(provider string, msg Message, defaultReplyTo string) (validMessage, error) {
	refuse := func(reason string) (validMessage, error) {
		return validMessage{}, &SendError{Provider: provider, Class: Permanent, Reason: reason}
	}
	// Line breaks are checked on the raw values before trimming, so a line
	// break at either edge is refused and a Reply-To made only of line breaks
	// never falls back to the configured default.
	if hasLineBreak(msg.To) {
		return refuse("the recipient contains a line break")
	}
	if hasLineBreak(msg.ReplyTo) {
		return refuse("the reply-to address contains a line break")
	}
	out := validMessage{Message: msg}
	out.To = strings.TrimSpace(msg.To)
	if out.To == "" {
		return refuse("the message has no recipient")
	}
	if !singleMailbox(out.To) {
		return refuse("the recipient is not one valid email address")
	}
	if hasLineBreak(msg.Subject) {
		return refuse("the subject contains a line break")
	}
	if strings.TrimSpace(msg.Subject) == "" {
		return refuse("the message has no subject")
	}
	if strings.TrimSpace(msg.Text) == "" {
		return refuse("the message has no plain-text body")
	}
	out.ReplyTo = strings.TrimSpace(msg.ReplyTo)
	if out.ReplyTo == "" {
		out.ReplyTo = defaultReplyTo
	}
	if out.ReplyTo != "" && !singleMailbox(out.ReplyTo) {
		return refuse("the reply-to address is not one valid email address")
	}
	if hasLineBreak(msg.IdempotencyKey) {
		return refuse("the idempotency key contains a line break")
	}
	if len(msg.Headers) > 0 {
		out.Headers = make(map[string]string, len(msg.Headers))
	}
	for name, value := range msg.Headers {
		if !validHeaderName(name) {
			return refuse("a custom header has an invalid name")
		}
		if hasLineBreak(value) {
			return refuse("a custom header value contains a line break")
		}
		lower := strings.ToLower(name)
		if reservedHeaders[lower] {
			return refuse("a custom header overrides a reserved header")
		}
		if lower == "message-id" {
			id, ok := messageIDValue(value)
			if !ok {
				return refuse("the custom Message-ID header is not one valid message ID")
			}
			if out.messageID != "" {
				return refuse("the message has more than one Message-ID header")
			}
			out.messageID = id
		}
		out.Headers[name] = value
	}
	return out, nil
}

// singleMailbox accepts exactly one mailbox without CR or LF.
func singleMailbox(value string) bool {
	if hasLineBreak(value) {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address != ""
}

func hasLineBreak(value string) bool { return strings.ContainsAny(value, "\r\n") }

// validHeaderName accepts an RFC 5322 field name: printable US-ASCII
// characters other than the colon.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for index := 0; index < len(name); index++ {
		if char := name[index]; char < 33 || char > 126 || char == ':' {
			return false
		}
	}
	return true
}

// messageIDValue accepts "<left@right>" with no space, angle bracket, or
// line break inside, and returns the part between the angle brackets.
func messageIDValue(value string) (string, bool) {
	value = strings.TrimSpace(value)
	inner, ok := strings.CutPrefix(value, "<")
	if !ok {
		return "", false
	}
	inner, ok = strings.CutSuffix(inner, ">")
	if !ok || strings.ContainsAny(inner, "<> \t\r\n") {
		return "", false
	}
	left, right, ok := strings.Cut(inner, "@")
	if !ok || left == "" || right == "" || strings.Contains(right, "@") {
		return "", false
	}
	return inner, true
}

// contextFailure classifies a canceled or expired context as transient and
// keeps the context error reachable through errors.Is.
func contextFailure(provider string, ctxErr error) *SendError {
	reason := "the send was canceled"
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		reason = "the send timed out"
	}
	return &SendError{Provider: provider, Class: Transient, Reason: reason, ctxErr: ctxErr}
}
