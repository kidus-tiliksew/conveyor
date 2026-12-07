package mailer

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

// SMTP driver against in-process SMTP fixtures on random loopback ports
// (req-outbound-email AC-2.2, AC-2.3; component-email-delivery invariants 5
// to 7). Certificates are generated in memory. No test reaches a live relay.

// testPKI is an in-memory CA and a leaf for 127.0.0.1 and localhost.
type testPKI struct {
	roots *x509.CertPool
	leaf  tls.Certificate
}

var (
	pkiOnce sync.Once
	pki     testPKI
)

func testCertificates(t *testing.T) testPKI {
	t.Helper()
	pkiOnce.Do(func() {
		caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			panic("generating the test CA key failed")
		}
		caTemplate := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mailer test CA"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}
		caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
		if err != nil {
			panic("creating the test CA certificate failed")
		}
		ca, err := x509.ParseCertificate(caDER)
		if err != nil {
			panic("parsing the test CA certificate failed")
		}
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			panic("generating the test leaf key failed")
		}
		leafTemplate := &x509.Certificate{
			SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, DNSNames: []string{"localhost"},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
		if err != nil {
			panic("creating the test leaf certificate failed")
		}
		pki.roots = x509.NewCertPool()
		pki.roots.AddCert(ca)
		pki.leaf = tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
	})
	return pki
}

// smtpSession records one connection.
type smtpSession struct {
	commands   []string
	tls        bool
	tlsVersion uint16
	authMech   string
	authUser   string
	authPass   string
	data       string
}

// fakeSMTP is a scripted SMTP server.
type fakeSMTP struct {
	t        *testing.T
	listener net.Listener
	port     int
	// implicit wraps the connection in TLS before the greeting.
	implicit bool
	// extensions are advertised after EHLO; STARTTLS is dropped once the
	// session uses TLS.
	extensions []string
	// tlsMax caps the server TLS version. Zero leaves the default.
	tlsMax uint16
	// stallGreeting accepts and never greets.
	stallGreeting bool
	// stallOn names commands that get no reply until the client closes.
	stallOn map[string]bool
	// ipv6 listens on [::1] instead of 127.0.0.1.
	ipv6 bool
	// dropAtQuit closes the connection at QUIT without a reply.
	dropAtQuit bool
	// replies override the final reply of a command: AUTH, MAIL, RCPT, and
	// DATA (the reply after the message ends).
	replies map[string]string

	mu       sync.Mutex
	sessions []*smtpSession
	done     chan struct{}
}

func newFakeSMTP(t *testing.T, configure func(*fakeSMTP)) *fakeSMTP {
	t.Helper()
	f := &fakeSMTP{t: t, extensions: []string{"STARTTLS", "AUTH PLAIN LOGIN", "8BITMIME"}, replies: map[string]string{}, done: make(chan struct{})}
	if configure != nil {
		configure(f)
	}
	loopback := "127.0.0.1:0"
	if f.ipv6 {
		loopback = "[::1]:0"
	}
	listener, err := net.Listen("tcp", loopback)
	if err != nil {
		if f.ipv6 {
			t.Skip("IPv6 loopback is not available")
		}
		t.Fatal("opening the fake relay listener failed")
	}
	f.listener = listener
	f.port = listener.Addr().(*net.TCPAddr).Port
	var wg sync.WaitGroup
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.serve(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		close(f.done)
		listener.Close()
		wg.Wait()
	})
	return f
}

func (f *fakeSMTP) tlsConfig() *tls.Config {
	cfg := &tls.Config{Certificates: []tls.Certificate{testCertificates(f.t).leaf}, MinVersion: tls.VersionTLS10}
	if f.tlsMax != 0 {
		cfg.MaxVersion = f.tlsMax
	}
	return cfg
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	session := &smtpSession{}
	f.mu.Lock()
	f.sessions = append(f.sessions, session)
	f.mu.Unlock()
	record := func(update func()) {
		f.mu.Lock()
		update()
		f.mu.Unlock()
	}
	if f.implicit {
		tlsConn := tls.Server(conn, f.tlsConfig())
		if tlsConn.Handshake() != nil {
			return
		}
		record(func() { session.tls, session.tlsVersion = true, tlsConn.ConnectionState().Version })
		conn = tlsConn
	}
	if f.stallGreeting {
		select {
		case <-f.done:
		case <-closed(conn):
		}
		return
	}
	reader, writer := bufio.NewReader(conn), bufio.NewWriter(conn)
	reply := func(lines ...string) bool {
		for _, line := range lines {
			if _, err := writer.WriteString(line + "\r\n"); err != nil {
				return false
			}
		}
		return writer.Flush() == nil
	}
	readLine := func() (string, bool) {
		line, err := reader.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err == nil
	}
	final := func(command, fallback string) string {
		if value, ok := f.replies[command]; ok {
			return value
		}
		return fallback
	}
	if !reply("220 fake.example ESMTP") {
		return
	}
	for {
		line, ok := readLine()
		if !ok {
			return
		}
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		// The session keeps only a known command label, never wire text, so
		// no failure message can print part of a line the client sent.
		label := commandLabel(verb)
		record(func() { session.commands = append(session.commands, label) })
		if f.stallOn[verb] {
			select {
			case <-f.done:
			case <-closed(conn):
			}
			return
		}
		switch verb {
		case "EHLO", "HELO":
			lines := []string{"250-fake.example"}
			for _, ext := range f.extensions {
				if ext == "STARTTLS" && session.tls {
					continue
				}
				lines = append(lines, "250-"+ext)
			}
			lines[len(lines)-1] = strings.Replace(lines[len(lines)-1], "250-", "250 ", 1)
			if !reply(lines...) {
				return
			}
		case "STARTTLS":
			if !reply("220 ready") {
				return
			}
			tlsConn := tls.Server(conn, f.tlsConfig())
			if tlsConn.Handshake() != nil {
				return
			}
			record(func() { session.tls, session.tlsVersion = true, tlsConn.ConnectionState().Version })
			conn = tlsConn
			reader, writer = bufio.NewReader(conn), bufio.NewWriter(conn)
		case "AUTH":
			fields := strings.Fields(line)
			mech := strings.ToUpper(fields[1])
			switch mech {
			case "PLAIN":
				encoded := ""
				if len(fields) > 2 {
					encoded = fields[2]
				} else {
					if !reply("334 ") {
						return
					}
					encoded, _ = readLine()
				}
				decoded, _ := base64.StdEncoding.DecodeString(encoded)
				parts := strings.Split(string(decoded), "\x00")
				if len(parts) == 3 {
					record(func() { session.authMech, session.authUser, session.authPass = mech, parts[1], parts[2] })
				}
			case "LOGIN":
				if !reply("334 " + base64.StdEncoding.EncodeToString([]byte("Username:"))) {
					return
				}
				user, _ := readLine()
				if !reply("334 " + base64.StdEncoding.EncodeToString([]byte("Password:"))) {
					return
				}
				pass, _ := readLine()
				decodedUser, _ := base64.StdEncoding.DecodeString(user)
				decodedPass, _ := base64.StdEncoding.DecodeString(pass)
				record(func() {
					session.authMech, session.authUser, session.authPass = mech, string(decodedUser), string(decodedPass)
				})
			}
			if !reply(final("AUTH", "235 2.7.0 authenticated")) {
				return
			}
		case "MAIL":
			if !reply(final("MAIL", "250 ok")) {
				return
			}
		case "RCPT":
			if !reply(final("RCPT", "250 ok")) {
				return
			}
		case "DATA":
			if !reply("354 end with a dot") {
				return
			}
			var body strings.Builder
			for {
				dataLine, ok := readLine()
				if !ok {
					return
				}
				if dataLine == "." {
					break
				}
				body.WriteString(strings.TrimPrefix(dataLine, ".") + "\r\n")
			}
			record(func() { session.data = body.String() })
			if !reply(final("DATA", "250 queued")) {
				return
			}
		case "NOOP", "RSET":
			if !reply(final(verb, "250 ok")) {
				return
			}
		case "QUIT":
			if !f.dropAtQuit {
				reply("221 bye")
			}
			return
		default:
			if !reply("502 unknown command") {
				return
			}
		}
	}
}

// closed reports when the peer closes conn.
func closed(conn net.Conn) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		close(out)
	}()
	return out
}

func (f *fakeSMTP) snapshot() []smtpSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]smtpSession, 0, len(f.sessions))
	for _, session := range f.sessions {
		copied := *session
		copied.commands = append([]string(nil), session.commands...)
		out = append(out, copied)
	}
	return out
}

// only returns the single session after the sender has returned. A server
// goroutine records QUIT just after it replies, so the read waits briefly.
func (f *fakeSMTP) only(t *testing.T) smtpSession {
	t.Helper()
	var sessions []smtpSession
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		sessions = f.snapshot()
		if len(sessions) == 1 && len(sessions[0].commands) > 0 && sessions[0].commands[len(sessions[0].commands)-1] == "QUIT" {
			return sessions[0]
		}
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions=%d", len(sessions))
	}
	return sessions[0]
}

func (f *fakeSMTP) host() string {
	if f.ipv6 {
		return "::1"
	}
	return "127.0.0.1"
}

func (f *fakeSMTP) sender(t *testing.T, edit func(*SMTPConfig)) Sender {
	t.Helper()
	cfg := SMTPConfig{
		Host: f.host(), Port: f.port, From: "Conveyor <conveyor@example.test>",
		TLSConfig: &tls.Config{RootCAs: testCertificates(t).roots},
	}
	if edit != nil {
		edit(&cfg)
	}
	sender, err := NewSMTP(cfg)
	if err != nil {
		t.Fatal("NewSMTP refused the fixture configuration")
	}
	return sender
}

func contains(commands []string, verb string) bool {
	for _, command := range commands {
		if command == verb {
			return true
		}
	}
	return false
}

func TestSMTPModeAndPortSelection(t *testing.T) {
	for _, tc := range []struct {
		port int
		tls  string
		mode smtpMode
		want int
	}{
		{0, "", smtpModeStartTLS, 587},
		{587, "", smtpModeStartTLS, 587},
		{465, "", smtpModeImplicit, 465},
		{25, "", smtpModeStartTLS, 25},
		{2525, "", smtpModeStartTLS, 2525},
		{465, config.SMTPTLSStartTLS, smtpModeStartTLS, 465},
		{587, config.SMTPTLSImplicit, smtpModeImplicit, 587},
		{465, config.SMTPTLSNone, smtpModePlain, 465},
		{587, config.SMTPTLSNone, smtpModePlain, 587},
	} {
		sender, err := NewSMTP(SMTPConfig{Host: "smtp.example.test", Port: tc.port, TLS: tc.tls, From: "c@example.test", TLSConfig: &tls.Config{MinVersion: tls.VersionTLS10}})
		if err != nil {
			t.Fatal("NewSMTP refused a valid mode and port")
		}
		s := sender.(*smtpSender)
		if s.mode != tc.mode || s.cfg.Port != tc.want {
			t.Fatalf("port %d tls %q: mode=%d port=%d", tc.port, tc.tls, s.mode, s.cfg.Port)
		}
		// The test trust override cannot lower the TLS floor, and the
		// server name defaults to the host.
		if s.tls.MinVersion != tls.VersionTLS12 || s.tls.ServerName != "smtp.example.test" {
			t.Fatalf("TLS floor %#x, server name set=%v", s.tls.MinVersion, s.tls.ServerName == "smtp.example.test")
		}
	}
	if _, err := NewSMTP(SMTPConfig{Host: "smtp.example.test", Port: 70000, From: "c@example.test"}); err == nil {
		t.Fatal("port out of range built a sender")
	}
}

func TestSMTPDefaultStartTLSPlainTextMessage(t *testing.T) {
	server := newFakeSMTP(t, nil)
	receipt, err := server.sender(t, func(cfg *SMTPConfig) { cfg.ReplyTo = "Support <support@example.test>" }).Send(t.Context(), Message{
		To: "invitee@example.test", Subject: "Sign in to Conveyor", Text: "Use this one-time sign-in link:\n" + fakeLink + "\n",
		Headers: map[string]string{"X-Conveyor-Category": "invitation"},
	})
	if err != nil {
		t.Fatal(errLabel(err))
	}
	session := server.only(t)
	if !session.tls || session.tlsVersion < tls.VersionTLS12 || !contains(session.commands, "STARTTLS") || session.authMech != "" {
		t.Fatalf("session: %s", sessionLabel(session))
	}
	if index := strings.Index(strings.Join(session.commands, " "), "STARTTLS"); index > strings.Index(strings.Join(session.commands, " "), "MAIL") {
		t.Fatalf("MAIL before STARTTLS: %v", session.commands)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(session.data))
	if err != nil {
		t.Fatal("the relay received a message that does not parse")
	}
	header := parsed.Header
	if header.Get("From") != `"Conveyor" <conveyor@example.test>` || header.Get("To") != "<invitee@example.test>" || header.Get("Subject") != "Sign in to Conveyor" || header.Get("Reply-To") != `"Support" <support@example.test>` || header.Get("X-Conveyor-Category") != "invitation" {
		t.Fatalf("headers differ from the expected set; names present: %v", headerNames(header))
	}
	if _, err := header.Date(); err != nil {
		t.Fatal("the Date header does not parse")
	}
	messageID := header.Get("Message-ID")
	if receipt.Provider != ProviderSMTP || receipt.MessageID == "" || receipt.MessageID != messageID || !strings.HasPrefix(messageID, "<") || !strings.Contains(messageID, "@") {
		t.Fatalf("%s, Message-ID present=%v, receipt matches header=%v", receiptLabel(receipt), messageID != "", receipt.MessageID == messageID)
	}
	mediaType, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mediaType != "text/plain" {
		t.Fatalf("Content-Type parses=%v media type=%s, want text/plain", err == nil, mediaTypeLabel(mediaType))
	}
	body, _ := io.ReadAll(parsed.Body)
	if decoded := decodeQP(string(body)); strings.Count(decoded, fakeLink) != 1 {
		t.Fatalf("the body carries the link %d times, want 1", strings.Count(decoded, fakeLink))
	}
	if header.Get("User-Agent") != "" || header.Get("X-Mailer") != "" {
		t.Fatal("the message carries a library user agent header")
	}
}

func TestSMTPMultipartAlternativeAndSuppliedMessageID(t *testing.T) {
	server := newFakeSMTP(t, nil)
	receipt, err := server.sender(t, nil).Send(t.Context(), Message{
		To: "invitee@example.test", Subject: "Digest", Text: "plain version", HTML: "<p>html version</p>",
		ReplyTo: "own@example.test",
		Headers: map[string]string{"message-id": "<digest-1@conveyor.example>", "In-Reply-To": "<prev@conveyor.example>"},
	})
	if err != nil {
		t.Fatal(errLabel(err))
	}
	parsed, err := mail.ReadMessage(strings.NewReader(server.only(t).data))
	if err != nil {
		t.Fatal("the relay received a message that does not parse")
	}
	if got := parsed.Header.Get("Message-ID"); got != "<digest-1@conveyor.example>" || receipt.MessageID != got {
		t.Fatalf("Message-ID matches the supplied ID=%v, receipt matches=%v", got == "<digest-1@conveyor.example>", receipt.MessageID == got)
	}
	if parsed.Header.Get("In-Reply-To") != "<prev@conveyor.example>" || parsed.Header.Get("Reply-To") != "<own@example.test>" {
		t.Fatalf("headers differ from the expected set; names present: %v", headerNames(parsed.Header))
	}
	if ids := parsed.Header["Message-Id"]; len(ids) != 1 {
		t.Fatalf("the message has %d Message-ID headers, want 1", len(parsed.Header["Message-Id"]))
	}
	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("Content-Type parses=%v media type=%s, want multipart/alternative", err == nil, mediaTypeLabel(mediaType))
	}
	reader := multipart.NewReader(parsed.Body, params["boundary"])
	var types []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal("a MIME part does not parse")
		}
		partType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		types = append(types, partType)
	}
	if strings.Join(types, ",") != "text/plain,text/html" {
		labels := make([]string, len(types))
		for index, partType := range types {
			labels[index] = mediaTypeLabel(partType)
		}
		t.Fatalf("parts=%v, want [text/plain text/html]", labels)
	}
}

// TestSMTPAcceptedMessageIgnoresQuitFailure proves that a relay that drops
// the connection at QUIT, after it accepted the message, still yields a
// receipt, so a retry cannot send the message twice.
func TestSMTPAcceptedMessageIgnoresQuitFailure(t *testing.T) {
	server := newFakeSMTP(t, func(f *fakeSMTP) { f.dropAtQuit = true })
	receipt, err := server.sender(t, nil).Send(t.Context(), sampleMessage())
	if err != nil || receipt.Provider != ProviderSMTP || receipt.MessageID == "" {
		t.Fatalf("%s, %s", receiptLabel(receipt), errLabel(err))
	}
	if session := server.only(t); session.data == "" {
		t.Fatalf("session: %s", sessionLabel(session))
	}
}

func TestSMTPExplicitTLSModes(t *testing.T) {
	t.Run("implicit", func(t *testing.T) {
		server := newFakeSMTP(t, func(f *fakeSMTP) { f.implicit = true })
		if _, err := server.sender(t, func(cfg *SMTPConfig) { cfg.TLS = config.SMTPTLSImplicit }).Send(t.Context(), sampleMessage()); err != nil {
			t.Fatal(errLabel(err))
		}
		session := server.only(t)
		if !session.tls || session.tlsVersion < tls.VersionTLS12 || contains(session.commands, "STARTTLS") || session.data == "" {
			t.Fatalf("session: %s", sessionLabel(session))
		}
	})
	t.Run("starttls", func(t *testing.T) {
		server := newFakeSMTP(t, nil)
		if _, err := server.sender(t, func(cfg *SMTPConfig) { cfg.TLS = config.SMTPTLSStartTLS }).Send(t.Context(), sampleMessage()); err != nil {
			t.Fatal(errLabel(err))
		}
		if session := server.only(t); !session.tls || !contains(session.commands, "STARTTLS") {
			t.Fatalf("session: %s", sessionLabel(session))
		}
	})
	t.Run("none uses no TLS even when offered", func(t *testing.T) {
		server := newFakeSMTP(t, nil)
		if _, err := server.sender(t, func(cfg *SMTPConfig) { cfg.TLS = config.SMTPTLSNone }).Send(t.Context(), sampleMessage()); err != nil {
			t.Fatal(errLabel(err))
		}
		if session := server.only(t); session.tls || contains(session.commands, "STARTTLS") || session.data == "" {
			t.Fatalf("session: %s", sessionLabel(session))
		}
	})
}

func TestSMTPTLSRefusals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*fakeSMTP)
		edit      func(*SMTPConfig)
		reason    string
	}{
		{"no STARTTLS offered", func(f *fakeSMTP) { f.extensions = []string{"AUTH PLAIN"} }, nil, "the SMTP server does not offer STARTTLS"},
		{"STARTTLS below TLS 1.2", func(f *fakeSMTP) { f.tlsMax = tls.VersionTLS11 }, nil, "the TLS handshake with the SMTP server failed"},
		{"implicit below TLS 1.2", func(f *fakeSMTP) { f.implicit, f.tlsMax = true, tls.VersionTLS11 }, func(cfg *SMTPConfig) { cfg.TLS = config.SMTPTLSImplicit }, "the TLS handshake with the SMTP server failed"},
		{"untrusted certificate", nil, func(cfg *SMTPConfig) { cfg.TLSConfig = nil }, "the SMTP server TLS certificate is not trusted"},
		{"implicit untrusted certificate", func(f *fakeSMTP) { f.implicit = true }, func(cfg *SMTPConfig) { cfg.TLS, cfg.TLSConfig = config.SMTPTLSImplicit, nil }, "the SMTP server TLS certificate is not trusted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeSMTP(t, tc.configure)
			_, err := server.sender(t, tc.edit).Send(t.Context(), sampleMessage())
			var sendErr *SendError
			if !errors.As(err, &sendErr) || sendErr.Reason != tc.reason || !IsPermanent(err) {
				t.Fatalf("%s, want permanent %q", errLabel(err), tc.reason)
			}
			for _, session := range server.snapshot() {
				if contains(session.commands, "MAIL") || contains(session.commands, "AUTH") || session.data != "" {
					t.Fatalf("message or credentials left without TLS: %s", sessionLabel(session))
				}
			}
			assertSafeError(t, err)
		})
	}
}

func TestSMTPAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extensions []string
		mech       string
	}{
		{"PLAIN preferred", []string{"STARTTLS", "AUTH LOGIN PLAIN"}, "PLAIN"},
		{"LOGIN when PLAIN is absent", []string{"STARTTLS", "AUTH LOGIN CRAM-MD5"}, "LOGIN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeSMTP(t, func(f *fakeSMTP) { f.extensions = tc.extensions })
			if _, err := server.sender(t, func(cfg *SMTPConfig) { cfg.Username, cfg.Password = fakeUser, fakePassword }).Send(t.Context(), sampleMessage()); err != nil {
				t.Fatal(errLabel(err))
			}
			session := server.only(t)
			if session.authMech != tc.mech || session.authUser != fakeUser || session.authPass != fakePassword || !session.tls {
				t.Fatalf("session: %s", sessionLabel(session))
			}
		})
	}
	t.Run("no PLAIN or LOGIN", func(t *testing.T) {
		server := newFakeSMTP(t, func(f *fakeSMTP) { f.extensions = []string{"STARTTLS", "AUTH CRAM-MD5"} })
		_, err := server.sender(t, func(cfg *SMTPConfig) { cfg.Username, cfg.Password = fakeUser, fakePassword }).Send(t.Context(), sampleMessage())
		if !IsPermanent(err) || !strings.Contains(err.Error(), "no safe PLAIN or LOGIN") {
			t.Fatal(errLabel(err))
		}
		assertSafeError(t, err)
	})
}

// TestSMTPReplyClassification uses structured reply codes in every phase,
// AUTH included: 4xx is transient and 5xx is permanent.
func TestSMTPReplyClassification(t *testing.T) {
	echo := " " + fakeUser + " " + fakePassword + " invitee@example.test " + fakeLink
	for _, tc := range []struct {
		command string
		reply   string
		class   Class
		code    int
	}{
		{"AUTH", "454 4.7.0 temporary authentication failure" + echo, Transient, 454},
		{"AUTH", "535 5.7.8 authentication credentials invalid" + echo, Permanent, 535},
		{"MAIL", "451 4.3.0 try again later" + echo, Transient, 451},
		{"MAIL", "553 5.1.8 sender refused" + echo, Permanent, 553},
		{"RCPT", "452 4.2.2 mailbox full" + echo, Transient, 452},
		{"RCPT", "550 5.1.1 no such user" + echo, Permanent, 550},
		{"DATA", "421 4.3.2 shutting down" + echo, Transient, 421},
		{"DATA", "554 5.6.0 message refused" + echo, Permanent, 554},
	} {
		t.Run(tc.command+" "+tc.reply[:3], func(t *testing.T) {
			server := newFakeSMTP(t, func(f *fakeSMTP) { f.replies[tc.command] = tc.reply })
			receipt, err := server.sender(t, func(cfg *SMTPConfig) { cfg.Username, cfg.Password = fakeUser, fakePassword }).Send(t.Context(), sampleMessage())
			var sendErr *SendError
			if !errors.As(err, &sendErr) || receipt != (Receipt{}) {
				t.Fatalf("%s, %s", receiptLabel(receipt), errLabel(err))
			}
			if sendErr.Class != tc.class || sendErr.SMTPCode != tc.code || sendErr.Provider != ProviderSMTP {
				t.Fatalf("%s, want %s with SMTP %d", errLabel(sendErr), tc.class, tc.code)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("(SMTP %d)", tc.code)) {
				t.Fatalf("the error text lacks the SMTP %d code", tc.code)
			}
			if provider, ok := ErrorProvider(err); !ok || provider != ProviderSMTP {
				t.Fatalf("provider=%q", providerLabel(provider))
			}
			if _, ok := RetryAfter(err); ok {
				t.Fatal("SMTP failure carried a retry delay")
			}
			assertSafeError(t, err)
		})
	}
}

// TestSMTPContextDeadlines proves that a stalled relay returns by the
// caller's deadline and by the driver's own send bound, and that a refused
// connection is a transient network failure.
func TestSMTPContextDeadlines(t *testing.T) {
	stalled := newFakeSMTP(t, func(f *fakeSMTP) { f.stallGreeting = true })
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	begin := time.Now()
	_, err := stalled.sender(t, nil).Send(ctx, sampleMessage())
	if !IsTransient(err) || !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 5*time.Second {
		t.Fatalf("caller deadline: %s after %v", errLabel(err), time.Since(begin))
	}
	begin = time.Now()
	_, err = stalled.sender(t, func(cfg *SMTPConfig) { cfg.SendTimeout = 300 * time.Millisecond }).Send(t.Context(), sampleMessage())
	if !IsTransient(err) || time.Since(begin) > 5*time.Second {
		t.Fatalf("send bound: %s after %v", errLabel(err), time.Since(begin))
	}
	implicitStalled := newFakeSMTP(t, func(f *fakeSMTP) { f.implicit, f.stallGreeting = true, true })
	ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	begin = time.Now()
	_, err = implicitStalled.sender(t, func(cfg *SMTPConfig) { cfg.TLS = config.SMTPTLSImplicit }).Send(ctx, sampleMessage())
	if !IsTransient(err) || !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 5*time.Second {
		t.Fatalf("implicit caller deadline: %s after %v", errLabel(err), time.Since(begin))
	}

	canceled, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	fresh := newFakeSMTP(t, nil)
	_, err = fresh.sender(t, nil).Send(canceled, sampleMessage())
	if !IsTransient(err) || !errors.Is(err, context.Canceled) || len(fresh.snapshot()) != 0 {
		t.Fatalf("canceled send: %s, sessions=%d", errLabel(err), len(fresh.snapshot()))
	}

	host, port, _ := countingListener(t)
	_, err = (&fakeSMTP{port: port}).sender(t, func(cfg *SMTPConfig) { cfg.Host = host; cfg.TLS = config.SMTPTLSNone }).Send(t.Context(), sampleMessage())
	if !IsTransient(err) {
		t.Fatalf("closed connection: %s", errLabel(err))
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("opening the refused-port listener failed")
	}
	refusedPort := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	_, err = (&fakeSMTP{port: refusedPort}).sender(t, nil).Send(t.Context(), sampleMessage())
	if !IsTransient(err) || err.Error() != "smtp mail delivery failed, transient: a network error stopped the SMTP exchange" {
		t.Fatalf("refused connection: %s", errLabel(err))
	}
}

func decodeQP(body string) string {
	body = strings.ReplaceAll(body, "=\r\n", "")
	body = strings.ReplaceAll(body, "=3D", "=")
	return body
}

// TestSMTPIPv6LiteralHost proves that an IPv6 literal host dials as
// [host]:port, with STARTTLS verified against the literal.
func TestSMTPIPv6LiteralHost(t *testing.T) {
	server := newFakeSMTP(t, func(f *fakeSMTP) { f.ipv6 = true })
	receipt, err := server.sender(t, nil).Send(t.Context(), sampleMessage())
	if err != nil || receipt.MessageID == "" {
		t.Fatalf("%s, %s", receiptLabel(receipt), errLabel(err))
	}
	if session := server.only(t); !session.tls || session.data == "" {
		t.Fatalf("session: %s", sessionLabel(session))
	}
}

// TestSMTPRefusesHostWithPort proves that the constructor refuses a host that
// carries a port or another non-host form, before any network I/O.
func TestSMTPRefusesHostWithPort(t *testing.T) {
	for _, host := range []string{"smtp.example.test:587", "[::1]:25", "[::1]", "smtp://smtp.example.test", "smtp example"} {
		if _, err := NewSMTP(SMTPConfig{Host: host, From: "c@example.test"}); err == nil || strings.Contains(err.Error(), host) {
			t.Fatalf("host form of length %d: refused=%v", len(host), err != nil)
		}
	}
	for _, host := range []string{"smtp.example.test", "127.0.0.1", "::1", "2001:db8::25"} {
		if _, err := NewSMTP(SMTPConfig{Host: host, From: "c@example.test"}); err != nil {
			t.Fatal("a valid host form was refused")
		}
	}
}

// TestSMTPCommandTimeoutBoundsGreetingAndNoop proves that Timeout, not the
// longer send bound, ends a relay that stalls before its greeting or before
// its NOOP reply.
func TestSMTPCommandTimeoutBoundsGreetingAndNoop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*fakeSMTP)
	}{
		{"greeting", func(f *fakeSMTP) { f.stallGreeting = true }},
		{"NOOP", func(f *fakeSMTP) { f.stallOn = map[string]bool{"NOOP": true} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeSMTP(t, tc.configure)
			begin := time.Now()
			_, err := server.sender(t, func(cfg *SMTPConfig) {
				cfg.Timeout, cfg.SendTimeout = 300*time.Millisecond, time.Minute
			}).Send(t.Context(), sampleMessage())
			if !IsTransient(err) || time.Since(begin) > 10*time.Second {
				t.Fatalf("%s after %v", errLabel(err), time.Since(begin))
			}
			assertSafeError(t, err)
			for _, session := range server.snapshot() {
				if contains(session.commands, "MAIL") || session.data != "" {
					t.Fatalf("message sent after a stall: %s", sessionLabel(session))
				}
			}
		})
	}
}

// TestSMTPAcceptedMessageIgnoresResetFailure proves that a failed RSET after
// the relay accepted DATA still yields a receipt, so the caller never
// reports an accepted message as failed.
func TestSMTPAcceptedMessageIgnoresResetFailure(t *testing.T) {
	for _, reply := range []string{"421 4.3.2 closing", "554 5.0.0 refused"} {
		server := newFakeSMTP(t, func(f *fakeSMTP) { f.replies["RSET"] = reply })
		receipt, err := server.sender(t, nil).Send(t.Context(), sampleMessage())
		if err != nil || receipt.Provider != ProviderSMTP || receipt.MessageID == "" {
			t.Fatalf("RSET %s: %s, %s", reply[:3], receiptLabel(receipt), errLabel(err))
		}
		if session := server.only(t); session.data == "" || !contains(session.commands, "RSET") {
			t.Fatalf("session: %s", sessionLabel(session))
		}
	}
	// A refusal at the end of DATA is still a failure.
	server := newFakeSMTP(t, func(f *fakeSMTP) { f.replies["DATA"] = "554 5.6.0 refused" })
	if _, err := server.sender(t, nil).Send(t.Context(), sampleMessage()); !IsPermanent(err) {
		t.Fatalf("refused DATA: %s", errLabel(err))
	}
}

// sessionLabel describes a relay session without its credentials or message
// data.
func sessionLabel(session smtpSession) string {
	commands := make([]string, len(session.commands))
	for index, command := range session.commands {
		commands[index] = commandLabel(command)
	}
	mech := session.authMech
	switch mech {
	case "PLAIN", "LOGIN", "":
	default:
		mech = "unknown"
	}
	return fmt.Sprintf("tls=%v version=%#x commands=%v auth=%q data bytes=%d", session.tls, session.tlsVersion, commands, mech, len(session.data))
}

// headerNames lists header names only, never their values, and labels a
// name outside the expected set unknown.
func headerNames(header mail.Header) []string {
	names := make([]string, 0, len(header))
	for name := range header {
		switch name {
		case "Content-Transfer-Encoding", "Content-Type", "Date", "From", "In-Reply-To", "Message-Id",
			"Mime-Version", "References", "Reply-To", "Subject", "To", "User-Agent", "X-Mailer":
			names = append(names, name)
		default:
			names = append(names, "unknown")
		}
	}
	slices.Sort(names)
	return names
}

// commandLabel names an SMTP command from the closed set the fake relay
// understands and labels any other first word UNKNOWN.
func commandLabel(verb string) string {
	switch verb {
	case "EHLO", "HELO", "STARTTLS", "AUTH", "MAIL", "RCPT", "DATA", "NOOP", "RSET", "QUIT":
		return verb
	}
	return "UNKNOWN"
}

// mediaTypeLabel names a media type from the expected set and labels any
// other value unknown.
func mediaTypeLabel(mediaType string) string {
	switch mediaType {
	case "text/plain", "text/html", "multipart/alternative", "multipart/mixed", "":
		return mediaType
	}
	return "unknown"
}
