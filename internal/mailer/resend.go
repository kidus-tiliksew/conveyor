package mailer

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultResendTimeout bounds one Resend request.
const DefaultResendTimeout = 30 * time.Second

// maxResendResponse bounds the bytes read from a Resend response.
const maxResendResponse = 64 << 10

// ResendConfig configures the Resend driver. BaseURL is an https origin
// with an optional path prefix. TLSConfig is an in-memory trust override for
// tests. A nil value keeps the system roots.
type ResendConfig struct {
	APIKey  string
	BaseURL string
	From    string
	ReplyTo string
	Timeout time.Duration
	// TLSConfig is cloned. It never enters persisted configuration.
	TLSConfig *tls.Config
}

type resendSender struct {
	apiKey   string
	endpoint string
	from     string
	replyTo  string
	client   *http.Client
	now      func() time.Time
}

// NewResend builds the Resend driver: a JSON POST to <base>/emails with
// Bearer authentication over net/http, with no vendor SDK
// (component-email-delivery invariant 4; req-outbound-email AC-2.1).
func NewResend(cfg ResendConfig) (Sender, error) {
	if strings.TrimSpace(cfg.APIKey) == "" || strings.TrimSpace(cfg.BaseURL) == "" || strings.TrimSpace(cfg.From) == "" {
		return nil, errors.New("mail settings: the resend provider needs an API key, a base URL, and a sender")
	}
	// The driver sends the Bearer key and the message to this endpoint, so
	// it refuses any endpoint other than plain HTTPS before it can make a
	// request (req-outbound-email AC-2.1; component-email-delivery
	// invariant 4).
	if !safeResendBaseURL(cfg.BaseURL) {
		return nil, errUnsafeResendBaseURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultResendTimeout
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.TLSConfig != nil {
		tlsConfig = cfg.TLSConfig.Clone()
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
	}
	transport.TLSClientConfig = tlsConfig
	return &resendSender{
		apiKey:   cfg.APIKey,
		endpoint: strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/") + "/emails",
		from:     cfg.From,
		replyTo:  cfg.ReplyTo,
		client: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			// A redirect could carry the key and the content to another
			// endpoint, so the driver never follows one.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: time.Now,
	}, nil
}

// errUnsafeResendBaseURL is the fixed refusal of an unsafe Resend endpoint.
// It never repeats the URL.
var errUnsafeResendBaseURL = errors.New("mail settings: the resend base URL must be an https URL with no user name, password, query, or fragment")

// safeResendBaseURL accepts an https URL with a host and no user
// information, query, fragment, or line break.
func safeResendBaseURL(raw string) bool {
	if strings.ContainsAny(raw, "\r\n") {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil &&
		parsed.Opaque == "" && parsed.RawQuery == "" && !parsed.ForceQuery && parsed.Fragment == ""
}

type resendRequest struct {
	From    string            `json:"from"`
	To      []string          `json:"to"`
	Subject string            `json:"subject"`
	Text    string            `json:"text"`
	HTML    string            `json:"html,omitempty"`
	ReplyTo string            `json:"reply_to,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Send posts one message. It validates the message before any request
// (component-email-delivery invariant 6).
func (s *resendSender) Send(ctx context.Context, msg Message) (Receipt, error) {
	valid, err := validate(ProviderResend, msg, s.replyTo)
	if err != nil {
		return Receipt{}, err
	}
	if err := ctx.Err(); err != nil {
		return Receipt{}, contextFailure(ProviderResend, err)
	}
	body, err := json.Marshal(resendRequest{
		From: s.from, To: []string{valid.To}, Subject: valid.Subject, Text: valid.Text,
		HTML: valid.HTML, ReplyTo: valid.ReplyTo, Headers: valid.Headers,
	})
	if err != nil {
		return Receipt{}, &SendError{Provider: ProviderResend, Class: Permanent, Reason: "the message could not be encoded"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return Receipt{}, &SendError{Provider: ProviderResend, Class: Permanent, Reason: "the request could not be built"}
	}
	request.Header.Set("Authorization", "Bearer "+s.apiKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if valid.IdempotencyKey != "" {
		request.Header.Set("Idempotency-Key", valid.IdempotencyKey)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return Receipt{}, s.transportFailure(ctx, err)
	}
	defer response.Body.Close()
	payload, readErr := io.ReadAll(io.LimitReader(response.Body, maxResendResponse))
	switch status := response.StatusCode; {
	case status >= 200 && status < 300:
		if readErr != nil {
			return Receipt{}, s.transportFailure(ctx, readErr)
		}
		var accepted struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(payload, &accepted) != nil || strings.TrimSpace(accepted.ID) == "" {
			// The provider can have accepted the message. A retry with the
			// same idempotency key returns the same answer.
			return Receipt{}, &SendError{Provider: ProviderResend, Class: Transient, Reason: "the provider answer had no message ID", HTTPStatus: status}
		}
		return Receipt{Provider: ProviderResend, MessageID: accepted.ID}, nil
	case status == http.StatusTooManyRequests:
		failure := &SendError{Provider: ProviderResend, Class: Transient, Reason: "the provider limited the request rate", HTTPStatus: status}
		failure.retryAfter, failure.hasRetryAfter = parseRetryAfter(response.Header.Get("Retry-After"), s.now())
		return Receipt{}, failure
	case status >= 500:
		return Receipt{}, &SendError{Provider: ProviderResend, Class: Transient, Reason: "the provider had a server error", HTTPStatus: status}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Receipt{}, &SendError{Provider: ProviderResend, Class: Permanent, Reason: "the provider refused the credentials", HTTPStatus: status}
	case status >= 400:
		return Receipt{}, &SendError{Provider: ProviderResend, Class: Permanent, Reason: "the provider refused the message", HTTPStatus: status}
	default:
		return Receipt{}, &SendError{Provider: ProviderResend, Class: Permanent, Reason: "the provider gave an unexpected answer", HTTPStatus: status}
	}
}

// transportFailure classifies a request that got no response. A failed
// certificate check is permanent because a retry meets the same
// certificate. Every other transport failure is a network failure and is
// transient. The net/http error text names the URL, so none of it is kept.
func (s *resendSender) transportFailure(ctx context.Context, err error) *SendError {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return contextFailure(ProviderResend, ctxErr)
	}
	if certificateFailure(err) {
		return &SendError{Provider: ProviderResend, Class: Permanent, Reason: "the provider TLS certificate is not trusted"}
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return &SendError{Provider: ProviderResend, Class: Transient, Reason: "the request timed out"}
	}
	return &SendError{Provider: ProviderResend, Class: Transient, Reason: "a network error stopped the request"}
}

// certificateFailure reports a TLS certificate verification failure.
func certificateFailure(err error) bool {
	var verification *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	return errors.As(err, &verification) || errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &invalid)
}

// parseRetryAfter reads delay-seconds or an HTTP date. A malformed value, a
// zero or negative delay, and a date that has passed are not usable.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 || seconds > int64((1<<63-1)/int64(time.Second)) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	delay := at.Sub(now)
	if delay <= 0 {
		return 0, false
	}
	return delay, true
}
