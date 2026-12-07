package config

// Outbound mail configuration (component-email-delivery; DEC-160). Every
// setting comes from the process environment only. MailConfig is never part
// of Config, WorkspaceDocument, or any other persisted type, so no mail
// credential can enter deployment YAML, a workspace document, a database row,
// or an event payload (req-outbound-email AC-1.5).

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	MailProviderEnv  = "CONVEYOR_MAIL_PROVIDER"
	MailFromEnv      = "CONVEYOR_MAIL_FROM"
	MailReplyToEnv   = "CONVEYOR_MAIL_REPLY_TO"
	ResendAPIKeyEnv  = "CONVEYOR_RESEND_API_KEY"
	ResendBaseURLEnv = "CONVEYOR_RESEND_BASE_URL"
	SMTPTLSEnv       = "CONVEYOR_SMTP_TLS"

	// DefaultResendBaseURL is the Resend API origin used when
	// CONVEYOR_RESEND_BASE_URL is unset.
	DefaultResendBaseURL = "https://api.resend.com"
	// DefaultSMTPPort is the SMTP submission port used when
	// CONVEYOR_SMTP_PORT is unset.
	DefaultSMTPPort = 587
)

// Mail providers. MailProviderNone is the resolved value of disabled mail.
const (
	MailProviderNone   = "none"
	MailProviderResend = "resend"
	MailProviderSMTP   = "smtp"
)

// SMTP TLS modes. SMTPTLSDefault leaves the choice to the port: implicit TLS
// on 465 and mandatory STARTTLS on every other port.
const (
	SMTPTLSDefault  = ""
	SMTPTLSStartTLS = "starttls"
	SMTPTLSImplicit = "implicit"
	SMTPTLSNone     = "none"
)

// MailConfig is the resolved outbound mail configuration. Provider is
// MailProviderNone when mail is disabled. Only the selected provider's
// settings are filled. The secret fields carry `json:"-"` and `yaml:"-"` so
// an accidental encode drops them, and String names no secret.
type MailConfig struct {
	Provider string
	From     string
	ReplyTo  string
	Resend   ResendMailConfig
	SMTP     SMTPMailConfig
}

// ResendMailConfig holds the Resend driver settings.
type ResendMailConfig struct {
	APIKey  string `json:"-" yaml:"-"`
	BaseURL string
}

// SMTPMailConfig holds the SMTP driver settings. TLS is one of the SMTPTLS
// modes.
type SMTPMailConfig struct {
	Host     string
	Port     int
	Username string `json:"-" yaml:"-"`
	Password string `json:"-" yaml:"-"`
	TLS      string
}

// Enabled reports whether a provider is selected.
func (c MailConfig) Enabled() bool {
	return c.Provider == MailProviderResend || c.Provider == MailProviderSMTP
}

// String names the provider and sender only, so formatting a MailConfig
// never prints an API key, a user name, or a password
// (req-outbound-email AC-4.1).
func (c MailConfig) String() string {
	if !c.Enabled() {
		return "mail delivery: disabled"
	}
	return fmt.Sprintf("mail delivery: provider=%s from=%s", c.Provider, c.From)
}

// GoString keeps %#v as safe as %v.
func (c MailConfig) GoString() string { return c.String() }

// MailConfigFromEnvironment resolves the outbound mail configuration from the
// process environment (req-outbound-email AC-1.1 to AC-1.5;
// component-email-delivery invariant 2). An error names the setting at fault
// and never repeats a value, so it is safe to print at startup.
func MailConfigFromEnvironment() (MailConfig, error) {
	return mailConfigFromLookup(os.Getenv)
}

func mailConfigFromLookup(getenv func(string) string) (MailConfig, error) {
	provider := strings.ToLower(strings.TrimSpace(getenv(MailProviderEnv)))
	resendKey := strings.TrimSpace(getenv(ResendAPIKeyEnv))
	smtpHost := strings.TrimSpace(getenv(SMTPHostEnv))
	switch provider {
	case MailProviderNone:
		// Explicit disablement wins over every other mail variable
		// (AC-1.4).
		return MailConfig{Provider: MailProviderNone}, nil
	case MailProviderResend, MailProviderSMTP, "":
	default:
		return MailConfig{}, fmt.Errorf("mail settings: %s must be resend, smtp, or none", MailProviderEnv)
	}
	// Line breaks are checked on the raw values before any trimming, so a
	// value made only of line breaks never reads as unset
	// (component-email-delivery invariants 2 and 6).
	for _, name := range []string{ResendAPIKeyEnv, SMTPHostEnv, MailFromEnv, SMTPFromEnv, MailReplyToEnv} {
		if hasLineBreak(getenv(name)) {
			return MailConfig{}, fmt.Errorf("mail settings: %s must not contain a line break", name)
		}
	}
	switch provider {
	case "":
		// Auto-detection (AC-1.3).
		switch {
		case resendKey != "" && smtpHost != "":
			return MailConfig{}, fmt.Errorf("mail settings: %s and %s are both set. Set %s to resend, smtp, or none", ResendAPIKeyEnv, SMTPHostEnv, MailProviderEnv)
		case resendKey != "":
			provider = MailProviderResend
		case smtpHost != "":
			provider = MailProviderSMTP
		default:
			return MailConfig{Provider: MailProviderNone}, nil
		}
	}

	cfg := MailConfig{Provider: provider}
	switch provider {
	case MailProviderResend:
		if resendKey == "" {
			return MailConfig{}, fmt.Errorf("mail settings: the resend provider needs %s", ResendAPIKeyEnv)
		}
		if !bearerToken(resendKey) {
			return MailConfig{}, fmt.Errorf("mail settings: %s must be one Bearer token of letters, digits, and the characters - . _ ~ + / =", ResendAPIKeyEnv)
		}
		baseURL, err := resendBaseURL(getenv(ResendBaseURLEnv))
		if err != nil {
			return MailConfig{}, err
		}
		cfg.Resend = ResendMailConfig{APIKey: resendKey, BaseURL: baseURL}
	case MailProviderSMTP:
		if smtpHost == "" {
			return MailConfig{}, fmt.Errorf("mail settings: the smtp provider needs %s", SMTPHostEnv)
		}
		if !smtpHostName(smtpHost) {
			return MailConfig{}, fmt.Errorf("mail settings: %s must be a host name or an IP address with no port. Set the port in %s", SMTPHostEnv, SMTPPortEnv)
		}
		port, err := smtpPort(getenv(SMTPPortEnv))
		if err != nil {
			return MailConfig{}, err
		}
		mode, err := smtpTLSMode(getenv(SMTPTLSEnv))
		if err != nil {
			return MailConfig{}, err
		}
		cfg.SMTP = SMTPMailConfig{
			Host: smtpHost, Port: port, TLS: mode,
			Username: strings.TrimSpace(getenv(SMTPUsernameEnv)),
			Password: getenv(SMTPPasswordEnv),
		}
	}

	from, fromEnv := strings.TrimSpace(getenv(MailFromEnv)), MailFromEnv
	if from == "" {
		from, fromEnv = strings.TrimSpace(getenv(SMTPFromEnv)), SMTPFromEnv
	}
	if from == "" {
		return MailConfig{}, fmt.Errorf("mail settings: the %s provider needs %s or %s", provider, MailFromEnv, SMTPFromEnv)
	}
	if !validMailbox(from) {
		return MailConfig{}, fmt.Errorf("mail settings: %s must be one valid email address", fromEnv)
	}
	cfg.From = from
	if replyTo := strings.TrimSpace(getenv(MailReplyToEnv)); replyTo != "" {
		if !validMailbox(replyTo) {
			return MailConfig{}, fmt.Errorf("mail settings: %s must be one valid email address", MailReplyToEnv)
		}
		cfg.ReplyTo = replyTo
	}
	return cfg, nil
}

func hasLineBreak(value string) bool { return strings.ContainsAny(value, "\r\n") }

// bearerToken accepts the RFC 6750 b64token syntax, so the key always forms
// one valid Authorization header value. It checks syntax only and never
// contacts the provider.
func bearerToken(value string) bool {
	body := strings.TrimRight(value, "=")
	if body == "" {
		return false
	}
	for index := 0; index < len(body); index++ {
		char := body[index]
		switch {
		case char >= 'A' && char <= 'Z', char >= 'a' && char <= 'z', char >= '0' && char <= '9':
		case strings.IndexByte("-._~+/", char) >= 0:
		default:
			return false
		}
	}
	return true
}

// smtpHostName accepts an IP address, IPv6 without brackets, or a DNS host
// name. It refuses a host with a port, because CONVEYOR_SMTP_PORT holds the
// port. It checks syntax only and never resolves the name.
func smtpHostName(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for index := 0; index < len(label); index++ {
			char := label[index]
			if !(char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-' || char == '_') {
				return false
			}
		}
	}
	return true
}

// validMailbox accepts exactly one mailbox, with or without a display name,
// and refuses CR and LF (component-email-delivery invariant 6).
func validMailbox(value string) bool {
	if strings.ContainsAny(value, "\r\n") {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address != ""
}

func resendBaseURL(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" && !hasLineBreak(raw) {
		return DefaultResendBaseURL, nil
	}
	parsed, err := ParseResendBaseURL(raw)
	if err != nil {
		return "", fmt.Errorf("mail settings: %s %s", ResendBaseURLEnv, resendBaseURLRule)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

// resendBaseURLRule names what a Resend base URL must be. Refusals never
// repeat the value.
const resendBaseURLRule = "must be an https URL with a host name, an optional port from 1 to 65535, and no user name, password, query, or fragment"

// ErrUnsafeResendBaseURL is the fixed refusal of ParseResendBaseURL. It never
// repeats the URL.
var ErrUnsafeResendBaseURL = errors.New("mail settings: the resend base URL " + resendBaseURLRule)

// ParseResendBaseURL is the one check of a Resend endpoint. The startup
// loader and the Resend driver constructor both use it, so neither can accept
// an endpoint the other refuses (req-outbound-email AC-2.1;
// component-email-delivery invariant 4). It trims surrounding spaces and
// refuses a CR or LF anywhere, any "?" or "#" (also a bare one), a scheme
// other than https, the opaque form, user information, an empty host name,
// and an explicit port that is empty, not a number, or outside 1 to 65535.
// The caller builds the request URL from the returned URL, never by joining
// strings.
func ParseResendBaseURL(raw string) (*url.URL, error) {
	if hasLineBreak(raw) {
		return nil, ErrUnsafeResendBaseURL
	}
	value := strings.TrimSpace(raw)
	if value == "" || strings.ContainsAny(value, "?#") {
		return nil, ErrUnsafeResendBaseURL
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Opaque != "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" ||
		parsed.Hostname() == "" || !validExplicitPort(parsed.Host) {
		return nil, ErrUnsafeResendBaseURL
	}
	return parsed, nil
}

// validExplicitPort accepts a URL host with no port, or with a port of 1 to
// 65535 written as digits only. A trailing ":" with no digits is refused.
func validExplicitPort(host string) bool {
	rest := host
	if strings.HasPrefix(host, "[") {
		end := strings.LastIndex(host, "]")
		if end < 0 {
			return false
		}
		rest = host[end+1:]
	} else if colon := strings.IndexByte(host, ':'); colon >= 0 {
		rest = host[colon:]
	} else {
		rest = ""
	}
	if rest == "" {
		return true
	}
	digits, ok := strings.CutPrefix(rest, ":")
	if !ok || digits == "" || len(digits) > 5 {
		return false
	}
	for index := 0; index < len(digits); index++ {
		if digits[index] < '0' || digits[index] > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(digits)
	return err == nil && port >= 1 && port <= 65535
}

func smtpPort(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultSMTPPort, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("mail settings: %s must be a number from 1 to 65535", SMTPPortEnv)
	}
	return port, nil
}

func smtpTLSMode(raw string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
	case SMTPTLSDefault, SMTPTLSStartTLS, SMTPTLSImplicit, SMTPTLSNone:
		return mode, nil
	default:
		return "", errors.New("mail settings: " + SMTPTLSEnv + " must be starttls, implicit, or none")
	}
}
