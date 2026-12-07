package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	gomail "github.com/wneessen/go-mail"
	gosmtp "github.com/wneessen/go-mail/smtp"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

// SMTP send bounds. DefaultSMTPTimeout bounds the dial and each later SMTP
// command. DefaultSMTPSendTimeout bounds one whole send when the caller's
// context has no earlier deadline.
const (
	DefaultSMTPTimeout     = 30 * time.Second
	DefaultSMTPSendTimeout = 2 * time.Minute
)

// SMTPConfig configures the SMTP driver. TLS is one of the config.SMTPTLS
// modes. TLSConfig is an in-memory trust override for tests: the driver
// clones it, keeps TLS 1.2 as the floor, and fills ServerName from Host when
// it is empty.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	TLS      string
	From     string
	ReplyTo  string
	// Timeout bounds the dial and each SMTP command. Zero uses
	// DefaultSMTPTimeout.
	Timeout time.Duration
	// SendTimeout bounds one send. Zero uses DefaultSMTPSendTimeout.
	SendTimeout time.Duration
	TLSConfig   *tls.Config
}

type smtpMode int

const (
	smtpModeStartTLS smtpMode = iota
	smtpModeImplicit
	smtpModePlain
)

type smtpSender struct {
	cfg  SMTPConfig
	mode smtpMode
	tls  *tls.Config
}

// NewSMTP builds the SMTP driver on github.com/wneessen/go-mail
// (component-email-delivery invariant 5; req-outbound-email AC-2.2). An
// explicit TLS mode wins over the port default and never changes the port.
// Without one, port 465 uses implicit TLS and every other port uses
// mandatory STARTTLS.
func NewSMTP(cfg SMTPConfig) (Sender, error) {
	if strings.TrimSpace(cfg.Host) == "" || strings.TrimSpace(cfg.From) == "" {
		return nil, errors.New("mail settings: the smtp provider needs a host and a sender")
	}
	// The host never carries a port, because Port holds it. An IPv6 literal
	// is accepted without brackets.
	if net.ParseIP(cfg.Host) == nil && strings.ContainsAny(cfg.Host, ":[]/ \t\r\n") {
		return nil, errors.New("mail settings: the smtp host must be a host name or an IP address with no port")
	}
	if cfg.Port == 0 {
		cfg.Port = config.DefaultSMTPPort
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, errors.New("mail settings: the smtp port must be a number from 1 to 65535")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultSMTPTimeout
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = DefaultSMTPSendTimeout
	}
	var mode smtpMode
	switch cfg.TLS {
	case config.SMTPTLSStartTLS:
		mode = smtpModeStartTLS
	case config.SMTPTLSImplicit:
		mode = smtpModeImplicit
	case config.SMTPTLSNone:
		mode = smtpModePlain
	case config.SMTPTLSDefault:
		mode = smtpModeStartTLS
		if cfg.Port == 465 {
			mode = smtpModeImplicit
		}
	default:
		return nil, errors.New("mail settings: the smtp TLS mode must be starttls, implicit, or none")
	}
	tlsConfig := &tls.Config{}
	if cfg.TLSConfig != nil {
		tlsConfig = cfg.TLSConfig.Clone()
	}
	if tlsConfig.MinVersion < tls.VersionTLS12 {
		tlsConfig.MinVersion = tls.VersionTLS12
	}
	if tlsConfig.ServerName == "" {
		tlsConfig.ServerName = cfg.Host
	}
	return &smtpSender{cfg: cfg, mode: mode, tls: tlsConfig}, nil
}

// Send delivers one message over one SMTP connection. It validates and
// builds the message before it dials, and it closes the connection when ctx
// ends, so a stalled server cannot hold the call past the caller's deadline.
func (s *smtpSender) Send(ctx context.Context, msg Message) (Receipt, error) {
	valid, err := validate(ProviderSMTP, msg, s.cfg.ReplyTo)
	if err != nil {
		return Receipt{}, err
	}
	message, err := s.buildMessage(valid)
	if err != nil {
		return Receipt{}, err
	}
	if err := ctx.Err(); err != nil {
		return Receipt{}, contextFailure(ProviderSMTP, err)
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()

	var dialed net.Conn
	options := []gomail.Option{
		gomail.WithPort(s.cfg.Port),
		gomail.WithTimeout(s.cfg.Timeout),
		gomail.WithTLSConfig(s.tls),
		gomail.WithDialContextFunc(s.dialer(ctx, &dialed)),
	}
	switch s.mode {
	case smtpModeImplicit:
		options = append(options, gomail.WithSSL())
	case smtpModeStartTLS:
		options = append(options, gomail.WithTLSPolicy(gomail.TLSMandatory))
	case smtpModePlain:
		options = append(options, gomail.WithTLSPolicy(gomail.NoTLS))
	}
	if s.cfg.Username != "" || s.cfg.Password != "" {
		options = append(options, gomail.WithSMTPAuthCustom(&plainOrLoginAuth{username: s.cfg.Username, password: s.cfg.Password}))
	}
	client, err := gomail.NewClient(s.cfg.Host, options...)
	if err != nil {
		return Receipt{}, &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the SMTP client could not be configured"}
	}
	smtpClient, err := client.DialToSMTPClientWithContext(ctx)
	if err != nil {
		return Receipt{}, classifySMTP(ctx, err)
	}
	// go-mail marks the message delivered when the relay accepts DATA, and
	// then sends RSET. A failed RSET or QUIT after acceptance does not change
	// the outcome, so a retry cannot send the message a second time.
	if err := client.SendWithSMTPClient(smtpClient, message); err != nil && !message.IsDelivered() {
		_ = client.CloseWithSMTPClient(smtpClient)
		return Receipt{}, classifySMTP(ctx, err)
	}
	// QUIT gets a short bound, and its result is ignored.
	if dialed != nil {
		_ = dialed.SetDeadline(time.Now().Add(quitTimeout))
	}
	_ = client.CloseWithSMTPClient(smtpClient)
	return Receipt{Provider: ProviderSMTP, MessageID: message.GetMessageID()}, nil
}

// quitTimeout bounds the QUIT exchange after an accepted message.
const quitTimeout = 5 * time.Second

// buildMessage formats an RFC 5322 message: Date and Message-ID always,
// text/plain alone, or multipart/alternative with the text part first.
func (s *smtpSender) buildMessage(valid validMessage) (*gomail.Msg, error) {
	refuse := func(reason string) (*gomail.Msg, error) {
		return nil, &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: reason}
	}
	message := gomail.NewMsg(gomail.WithNoDefaultUserAgent())
	if err := message.From(s.cfg.From); err != nil {
		return refuse("the sender is not one valid email address")
	}
	if err := message.To(valid.To); err != nil {
		return refuse("the recipient is not one valid email address")
	}
	if valid.ReplyTo != "" {
		if err := message.ReplyTo(valid.ReplyTo); err != nil {
			return refuse("the reply-to address is not one valid email address")
		}
	}
	message.Subject(valid.Subject)
	message.SetDate()
	names := make([]string, 0, len(valid.Headers))
	for name := range valid.Headers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if strings.EqualFold(name, "message-id") {
			continue
		}
		message.SetGenHeader(gomail.Header(name), valid.Headers[name])
	}
	if valid.messageID != "" {
		message.SetMessageIDWithValue(valid.messageID)
	} else {
		message.SetMessageID()
	}
	message.SetBodyString(gomail.TypeTextPlain, valid.Text)
	if valid.HTML != "" {
		message.AddAlternativeString(gomail.TypeTextHTML, valid.HTML)
	}
	return message, nil
}

// dialer returns go-mail's dial function. It dials TCP, or TLS for implicit
// mode, under ctx, and it closes the connection when ctx ends. go-mail
// bounds only the dial with its own timeout, so this close is what bounds
// the greeting and every later command by the caller's context. Send cancels
// ctx when it returns, so the watch never outlives the send. dialed receives
// the connection so that Send can bound QUIT. The connection
// is returned as dialed, so the SMTP client still sees a *tls.Conn in
// implicit mode.
func (s *smtpSender) dialer(ctx context.Context, dialed *net.Conn) gomail.DialContextFunc {
	// go-mail formats its address as host:port, which is not valid for an
	// IPv6 literal, so the dialer builds the address itself.
	address := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	return func(dialCtx context.Context, network, _ string) (net.Conn, error) {
		netDialer := &net.Dialer{}
		var conn net.Conn
		var err error
		if s.mode == smtpModeImplicit {
			conn, err = (&tls.Dialer{NetDialer: netDialer, Config: s.tls}).DialContext(dialCtx, network, address)
		} else {
			conn, err = netDialer.DialContext(dialCtx, network, address)
		}
		if err != nil {
			return nil, err
		}
		*dialed = conn
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		// go-mail resets the deadline only after NOOP, so this deadline
		// bounds the greeting, the opening commands, and the NOOP reply by
		// Timeout, never later than the send deadline.
		deadline := time.Now().Add(s.cfg.Timeout)
		if sendDeadline, ok := ctx.Deadline(); ok && sendDeadline.Before(deadline) {
			deadline = sendDeadline
		}
		_ = conn.SetDeadline(deadline)
		return conn, nil
	}
}

// plainOrLoginAuth uses PLAIN when the server advertises it and LOGIN
// otherwise (component-email-delivery invariant 5). go-mail's mechanisms
// refuse to send credentials over a connection without TLS, except to
// localhost.
type plainOrLoginAuth struct {
	username, password string
	selected           gosmtp.Auth
}

var errNoPlainOrLogin = errors.New("the SMTP server offers neither PLAIN nor LOGIN authentication")

func (a *plainOrLoginAuth) Start(server *gosmtp.ServerInfo) (string, []byte, error) {
	switch {
	case slices.ContainsFunc(server.Auth, func(m string) bool { return strings.EqualFold(m, "PLAIN") }):
		a.selected = gosmtp.PlainAuth("", a.username, a.password, server.Name, false)
	case slices.ContainsFunc(server.Auth, func(m string) bool { return strings.EqualFold(m, "LOGIN") }):
		a.selected = gosmtp.LoginAuth(a.username, a.password, server.Name, false)
	default:
		return "", nil, errNoPlainOrLogin
	}
	return a.selected.Start(server)
}

func (a *plainOrLoginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if a.selected == nil {
		return nil, errNoPlainOrLogin
	}
	return a.selected.Next(fromServer, more)
}

// classifySMTP classifies a go-mail failure from structured values only: the
// SMTP reply code of a *textproto.Error or a *gomail.SendError, the context
// error, and typed network and TLS errors (component-email-delivery
// invariant 7). SMTP 4xx is transient and 5xx is permanent, also during
// AUTH. No provider text is kept.
func classifySMTP(ctx context.Context, err error) *SendError {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return contextFailure(ProviderSMTP, ctxErr)
	}
	// The connection deadline can equal the send deadline, so a read can
	// time out a moment before ctx reports expiry.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return contextFailure(ProviderSMTP, context.DeadlineExceeded)
	}
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return smtpReplyFailure(reply.Code, "the SMTP server refused a command")
	}
	var sendErr *gomail.SendError
	if errors.As(err, &sendErr) {
		if code := sendErr.ErrorCode(); code >= 400 && code < 600 {
			return smtpReplyFailure(code, sendStepReason(sendErr.Reason))
		}
		switch sendErr.Reason {
		case gomail.ErrGetSender, gomail.ErrGetRcpts, gomail.ErrNoUnencoded:
			return &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the SMTP client refused the message"}
		}
		return &SendError{Provider: ProviderSMTP, Class: Transient, Reason: "a network error stopped the SMTP exchange"}
	}
	if certificateFailure(err) {
		return &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the SMTP server TLS certificate is not trusted"}
	}
	var alert tls.AlertError
	var recordHeader tls.RecordHeaderError
	var remote *net.OpError
	if errors.As(err, &alert) || errors.As(err, &recordHeader) || (errors.As(err, &remote) && remote.Op == "remote error") {
		return &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the TLS handshake with the SMTP server failed"}
	}
	if errors.Is(err, errNoPlainOrLogin) || errors.Is(err, gosmtp.ErrUnencrypted) {
		return &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the SMTP server offers no safe PLAIN or LOGIN authentication"}
	}
	if missingStartTLS(err) {
		return &SendError{Provider: ProviderSMTP, Class: Permanent, Reason: "the SMTP server does not offer STARTTLS"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &SendError{Provider: ProviderSMTP, Class: Transient, Reason: "the SMTP exchange timed out"}
	}
	var protocol textproto.ProtocolError
	if errors.As(err, &protocol) {
		return &SendError{Provider: ProviderSMTP, Class: Transient, Reason: "the SMTP server sent a malformed reply"}
	}
	if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) {
		return &SendError{Provider: ProviderSMTP, Class: Transient, Reason: "a network error stopped the SMTP exchange"}
	}
	// Every remaining failure happened during the exchange. A retry is safe,
	// and the queue bounds it.
	return &SendError{Provider: ProviderSMTP, Class: Transient, Reason: "the SMTP exchange failed"}
}

func smtpReplyFailure(code int, reason string) *SendError {
	class := Permanent
	if code >= 400 && code < 500 {
		class = Transient
	}
	return &SendError{Provider: ProviderSMTP, Class: class, Reason: reason, SMTPCode: code}
}

func sendStepReason(reason gomail.SendErrReason) string {
	switch reason {
	case gomail.ErrSMTPMailFrom:
		return "the SMTP server refused the sender"
	case gomail.ErrSMTPRcptTo:
		return "the SMTP server refused the recipient"
	case gomail.ErrSMTPData, gomail.ErrSMTPDataClose, gomail.ErrWriteContent:
		return "the SMTP server refused the message"
	default:
		return "the SMTP server refused a command"
	}
}

// missingStartTLS recognizes go-mail's refusal under its mandatory TLS
// policy. go-mail returns that refusal as text with no type or sentinel. This
// text is the library's own fixed message, not a provider reply.
func missingStartTLS(err error) bool {
	return strings.Contains(err.Error(), "target host does not support STARTTLS")
}
