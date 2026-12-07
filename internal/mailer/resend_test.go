package mailer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Resend driver against in-process TLS HTTP fixtures (req-outbound-email
// AC-2.1, AC-2.3; component-email-delivery invariants 4 and 7).

type resendCapture struct {
	method, path, auth, idempotency, contentType string
	hasIdempotency                               bool
	body                                         map[string]any
}

type resendFixture struct {
	server  *httptest.Server
	mu      sync.Mutex
	calls   []resendCapture
	respond func(w http.ResponseWriter, r *http.Request)
}

func newResendFixture(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *resendFixture {
	t.Helper()
	f := &resendFixture{respond: respond}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capture := resendCapture{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type")}
		capture.idempotency = r.Header.Get("Idempotency-Key")
		_, capture.hasIdempotency = r.Header["Idempotency-Key"]
		_ = json.Unmarshal(raw, &capture.body)
		f.mu.Lock()
		f.calls = append(f.calls, capture)
		f.mu.Unlock()
		f.respond(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *resendFixture) sender(t *testing.T, edit func(*ResendConfig)) Sender {
	t.Helper()
	cfg := ResendConfig{APIKey: fakeAPIKey, BaseURL: f.server.URL, From: "Conveyor <conveyor@example.test>", TLSConfig: f.server.Client().Transport.(*http.Transport).TLSClientConfig}
	if edit != nil {
		edit(&cfg)
	}
	sender, err := NewResend(cfg)
	if err != nil {
		t.Fatal("NewResend refused the fixture configuration")
	}
	return sender
}

func (f *resendFixture) captured() []resendCapture {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]resendCapture(nil), f.calls...)
}

func answer(status int, body string, headers map[string]string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		for key, value := range headers {
			w.Header().Set(key, value)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestResendRequestFieldsAndReceipt(t *testing.T) {
	f := newResendFixture(t, answer(http.StatusOK, `{"id":"re_msg_123"}`, nil))
	sender := f.sender(t, func(cfg *ResendConfig) { cfg.ReplyTo = "Support <support@example.test>"; cfg.BaseURL += "/" })
	msg := Message{
		To: "invitee@example.test", Subject: "Hello", Text: "plain body", HTML: "<p>html body</p>",
		Headers:        map[string]string{"In-Reply-To": "<prev@example.test>", "References": "<prev@example.test>", "Message-ID": "<custom@example.test>"},
		IdempotencyKey: "notify:approval:task-1",
	}
	receipt, err := sender.Send(t.Context(), msg)
	if err != nil {
		t.Fatal(errLabel(err))
	}
	if receipt != (Receipt{Provider: ProviderResend, MessageID: "re_msg_123"}) {
		t.Fatalf("%s, want the fixture ID", receiptLabel(receipt))
	}
	calls := f.captured()
	if len(calls) != 1 {
		t.Fatalf("calls=%d", len(calls))
	}
	call := calls[0]
	if call.method != http.MethodPost || call.path != "/emails" || call.auth != "Bearer "+fakeAPIKey || call.contentType != "application/json" || call.idempotency != "notify:approval:task-1" {
		t.Fatalf("request fields differ: method=%v path=%v auth=%v content-type=%v idempotency=%v",
			call.method == http.MethodPost, call.path == "/emails", call.auth == "Bearer "+fakeAPIKey, call.contentType == "application/json", call.idempotency == "notify:approval:task-1")
	}
	want := map[string]any{
		"from": "Conveyor <conveyor@example.test>", "to": []any{"invitee@example.test"}, "subject": "Hello",
		"text": "plain body", "html": "<p>html body</p>", "reply_to": "Support <support@example.test>",
		"headers": map[string]any{"In-Reply-To": "<prev@example.test>", "References": "<prev@example.test>", "Message-ID": "<custom@example.test>"},
	}
	if !reflect.DeepEqual(call.body, want) {
		t.Fatalf("request body differs in fields %v", jsonFieldDiff(call.body, want))
	}

	// Without an idempotency key, HTML, or headers the request omits them,
	// and a message reply-to overrides the configured one.
	if _, err := sender.Send(t.Context(), Message{To: "b@example.test", Subject: "S", Text: "T", ReplyTo: "own@example.test"}); err != nil {
		t.Fatal(errLabel(err))
	}
	second := f.captured()[1]
	if second.hasIdempotency {
		t.Fatal("the idempotency header was sent without a key")
	}
	if _, ok := second.body["html"]; ok || second.body["reply_to"] != "own@example.test" {
		t.Fatalf("html present=%v, message reply-to used=%v", ok, second.body["reply_to"] == "own@example.test")
	}
	if _, ok := second.body["headers"]; ok {
		t.Fatal("headers were sent for a message without headers")
	}
}

func TestResendBasePathPrefix(t *testing.T) {
	f := newResendFixture(t, answer(http.StatusOK, `{"id":"re_prefixed"}`, nil))
	sender := f.sender(t, func(cfg *ResendConfig) { cfg.BaseURL += "/proxy/api" })
	if _, err := sender.Send(t.Context(), sampleMessage()); err != nil {
		t.Fatal(errLabel(err))
	}
	if path := f.captured()[0].path; path != "/proxy/api/emails" {
		t.Fatalf("the request path was not the prefixed emails path (length %d)", len(path))
	}
}

func TestResendStatusClassification(t *testing.T) {
	future := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		name     string
		status   int
		headers  map[string]string
		body     string
		class    Class
		reason   string
		retry    time.Duration
		hasRetry bool
	}{
		{"400 permanent", 400, nil, `{"message":"bad"}`, Permanent, "the provider refused the message", 0, false},
		{"401 permanent", 401, nil, `{"message":"bad key"}`, Permanent, "the provider refused the credentials", 0, false},
		{"403 permanent", 403, nil, `{}`, Permanent, "the provider refused the credentials", 0, false},
		{"422 permanent", 422, nil, `{}`, Permanent, "the provider refused the message", 0, false},
		{"429 delay seconds", 429, map[string]string{"Retry-After": "7"}, `{}`, Transient, "the provider limited the request rate", 7 * time.Second, true},
		{"429 long delay is not capped", 429, map[string]string{"Retry-After": "86400"}, `{}`, Transient, "the provider limited the request rate", 24 * time.Hour, true},
		{"429 HTTP date", 429, map[string]string{"Retry-After": future}, `{}`, Transient, "the provider limited the request rate", -1, true},
		{"429 expired date", 429, map[string]string{"Retry-After": past}, `{}`, Transient, "the provider limited the request rate", 0, false},
		{"429 malformed", 429, map[string]string{"Retry-After": "soon"}, `{}`, Transient, "the provider limited the request rate", 0, false},
		{"429 negative", 429, map[string]string{"Retry-After": "-5"}, `{}`, Transient, "the provider limited the request rate", 0, false},
		{"429 zero", 429, map[string]string{"Retry-After": "0"}, `{}`, Transient, "the provider limited the request rate", 0, false},
		{"429 absent", 429, nil, `{}`, Transient, "the provider limited the request rate", 0, false},
		{"500 transient", 500, nil, `oops`, Transient, "the provider had a server error", 0, false},
		{"503 transient", 503, map[string]string{"Retry-After": "3"}, ``, Transient, "the provider had a server error", 0, false},
		{"200 without id", 200, nil, `{"id":""}`, Transient, "the provider answer had no message ID", 0, false},
		{"200 not JSON", 200, nil, `accepted`, Transient, "the provider answer had no message ID", 0, false},
		{"redirect not followed", 307, map[string]string{"Location": "https://elsewhere.example/steal"}, ``, Permanent, "the provider gave an unexpected answer", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResendFixture(t, answer(tc.status, tc.body, tc.headers))
			receipt, err := f.sender(t, nil).Send(t.Context(), sampleMessage())
			var sendErr *SendError
			if !errors.As(err, &sendErr) || receipt != (Receipt{}) {
				t.Fatalf("%s, %s", receiptLabel(receipt), errLabel(err))
			}
			if sendErr.Class != tc.class || sendErr.Reason != tc.reason || sendErr.HTTPStatus != tc.status || sendErr.Provider != ProviderResend {
				t.Fatalf("%s, want %s %q", errLabel(sendErr), tc.class, tc.reason)
			}
			if IsTransient(err) != (tc.class == Transient) || IsPermanent(err) != (tc.class == Permanent) {
				t.Fatalf("class helpers disagree: %s", errLabel(err))
			}
			retry, ok := RetryAfter(err)
			if ok != tc.hasRetry {
				t.Fatalf("RetryAfter=%v,%v", retry, ok)
			}
			if tc.retry >= 0 && retry != tc.retry {
				t.Fatalf("RetryAfter=%v want %v", retry, tc.retry)
			}
			if tc.retry < 0 && (retry < 80*time.Second || retry > 91*time.Second) {
				t.Fatalf("HTTP-date RetryAfter=%v", retry)
			}
			if calls := len(f.captured()); calls != 1 {
				t.Fatalf("calls=%d, a redirect or a retry was followed", calls)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for index, tc := range []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"120", 2 * time.Minute, true},
		{" 5 ", 5 * time.Second, true},
		{"Mon, 07 Dec 2026 12:00:30 GMT", 30 * time.Second, true},
		{"Monday, 07-Dec-26 12:01:00 GMT", time.Minute, true},
		{"Mon Dec  7 12:00:10 2026", 10 * time.Second, true},
		{"Mon, 07 Dec 2026 11:59:00 GMT", 0, false},
		{"Mon, 07 Dec 2026 12:00:00 GMT", 0, false},
		{"", 0, false},
		{"1.5", 0, false},
		{"99999999999999999999", 0, false},
		{"9223372036854775807", 0, false},
	} {
		got, ok := parseRetryAfter(tc.value, now)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("parseRetryAfter case %d gave %v,%v want %v,%v", index, got, ok, tc.want, tc.ok)
		}
	}
	// An HTTP date less than 1 second away is not usable; one exactly 1
	// second away is (component-email-delivery v2, Public surfaces).
	halfSecond := now.Add(500 * time.Millisecond)
	if got, ok := parseRetryAfter("Mon, 07 Dec 2026 12:00:01 GMT", halfSecond); ok || got != 0 {
		t.Fatalf("sub-second HTTP date gave %v,%v, want not usable", got, ok)
	}
	if got, ok := parseRetryAfter("Mon, 07 Dec 2026 12:00:01 GMT", now); !ok || got != time.Second {
		t.Fatalf("one-second HTTP date gave %v,%v, want 1s", got, ok)
	}
}

// TestResendFailuresAreSafe proves that no error text repeats the key, the
// recipient, the message, the URL, or the provider's echo of them.
func TestResendFailuresAreSafe(t *testing.T) {
	echo := `{"message":"bad key ` + fakeAPIKey + ` for invitee@example.test: ` + fakeLink + `"}`
	for _, status := range []int{400, 401, 429, 500} {
		f := newResendFixture(t, answer(status, echo, map[string]string{"X-Echo": fakeAPIKey}))
		_, err := f.sender(t, nil).Send(t.Context(), sampleMessage())
		if err == nil {
			t.Fatalf("status %d sent", status)
		}
		assertSafeError(t, err, f.server.URL)
	}
	// A failed certificate check is permanent. The fixture's own client
	// trust is left out, so the system roots refuse the test certificate.
	f := newResendFixture(t, answer(http.StatusOK, `{"id":"never"}`, nil))
	_, err := f.sender(t, func(cfg *ResendConfig) { cfg.TLSConfig = nil }).Send(t.Context(), sampleMessage())
	if !IsPermanent(err) || !strings.Contains(err.Error(), "TLS certificate is not trusted") {
		t.Fatalf("untrusted certificate: %s", errLabel(err))
	}
	assertSafeError(t, err, f.server.URL)
	// A refused connection is transient and names no URL.
	closed := newResendFixture(t, answer(http.StatusOK, `{}`, nil))
	sender := closed.sender(t, nil)
	closed.server.Close()
	_, err = sender.Send(t.Context(), sampleMessage())
	if !IsTransient(err) || err.Error() != "resend mail delivery failed, transient: a network error stopped the request" {
		t.Fatalf("closed server: %s", errLabel(err))
	}
	assertSafeError(t, err, closed.server.URL)
}

func assertSafeError(t *testing.T, err error, extra ...string) {
	t.Helper()
	text := err.Error()
	for index, secret := range append([]string{fakeAPIKey, fakeUser, fakePassword, fakeLink, "cv_signin_", "invitee@example.test", "Use this link", "127.0.0.1", "https://"}, extra...) {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("the error text repeats checked value %d", index)
		}
	}
}

// TestResendCancellationAndTimeouts proves that a canceled context sends
// nothing and that a stalled provider returns within the caller's deadline
// and the driver's own request bound.
func TestResendCancellationAndTimeouts(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var started atomic.Int64
	f := newResendFixture(t, func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.sender(t, nil).Send(canceled, sampleMessage())
	if !IsTransient(err) || !errors.Is(err, context.Canceled) || len(f.captured()) != 0 {
		t.Fatalf("canceled send: %s, calls=%d", errLabel(err), len(f.captured()))
	}

	deadline, cancelDeadline := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelDeadline()
	begin := time.Now()
	_, err = f.sender(t, nil).Send(deadline, sampleMessage())
	if !IsTransient(err) || !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 5*time.Second {
		t.Fatalf("stalled send: %s after %v", errLabel(err), time.Since(begin))
	}
	assertSafeError(t, err, f.server.URL)

	begin = time.Now()
	_, err = f.sender(t, func(cfg *ResendConfig) { cfg.Timeout = 200 * time.Millisecond }).Send(t.Context(), sampleMessage())
	if !IsTransient(err) || err.Error() != "resend mail delivery failed, transient: the request timed out" || time.Since(begin) > 5*time.Second {
		t.Fatalf("driver timeout: %s after %v", errLabel(err), time.Since(begin))
	}
	if started.Load() != 2 {
		t.Fatalf("stalled requests=%d", started.Load())
	}
}

// recordingTransport answers every request with a fixed success and records
// the request URL, so a test sees where a sender would post.
type recordingTransport struct {
	mu   sync.Mutex
	urls []*url.URL
}

func (r *recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.urls = append(r.urls, request.URL)
	r.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"re_recorded"}`)), Request: request}, nil
}

// TestNewResendEndpointTable proves that the constructor accepts exactly the
// endpoints the startup loader accepts, posts to <base path>/emails built
// from the parsed URL, and refuses every other form with a fixed error and
// no request (req-outbound-email AC-2.1; component-email-delivery
// invariant 4).
func TestNewResendEndpointTable(t *testing.T) {
	accepted := []struct{ raw, request string }{
		{"https://api.resend.com", "https://api.resend.com/emails"},
		{"https://api.resend.com/", "https://api.resend.com/emails"},
		{" https://api.resend.com ", "https://api.resend.com/emails"},
		{"https://host.example:8443", "https://host.example:8443/emails"},
		{"https://host.example/prefix", "https://host.example/prefix/emails"},
		{"https://host.example/prefix/", "https://host.example/prefix/emails"},
		{"https://127.0.0.1:8443", "https://127.0.0.1:8443/emails"},
		{"https://[::1]:8443", "https://[::1]:8443/emails"},
	}
	for index, tc := range accepted {
		sender, err := NewResend(ResendConfig{APIKey: fakeAPIKey, BaseURL: tc.raw, From: "conveyor@example.test"})
		if err != nil {
			t.Fatalf("accepted endpoint case %d was refused", index)
		}
		recorder := &recordingTransport{}
		sender.(*resendSender).client.Transport = recorder
		if _, err := sender.Send(t.Context(), sampleMessage()); err != nil {
			t.Fatalf("accepted endpoint case %d failed to send", index)
		}
		if len(recorder.urls) != 1 || recorder.urls[0].String() != tc.request || recorder.urls[0].RawQuery != "" || recorder.urls[0].Fragment != "" {
			t.Fatalf("accepted endpoint case %d posted to an unexpected URL (%d requests)", index, len(recorder.urls))
		}
	}

	// A counting TLS server stands behind the refused forms that name a
	// reachable host. No refused form may reach it.
	var hits atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"id":"never"}`)
	}))
	t.Cleanup(server.Close)
	hostPort := strings.TrimPrefix(server.URL, "https://")
	refused := []string{
		"http://api.resend.com", "ftp://api.resend.com", "api.resend.com", "http://" + hostPort,
		"https://:443", "https:///emails", "https://",
		"https://host.example:", "https://host.example:0", "https://host.example:65536", "https://host.example:abc", "https://[::1]:", "https://[::1]:99999",
		"https://user@host.example", "https://user:pass@host.example", "https://user:" + fakeAPIKey + "@" + hostPort,
		"https://host.example?", "https://host.example/api?", "https://host.example/api?key=value", server.URL + "?", server.URL + "/api?",
		"https://host.example#", "https://host.example/api#", "https://host.example/api#part", server.URL + "#", server.URL + "/api#",
		"https:host.example", "https:" + hostPort,
		"https://host.example\n", "https://host.\rexample", "\nhttps://host.example", server.URL + "\r\n",
	}
	for index, raw := range refused {
		sender, err := NewResend(ResendConfig{APIKey: fakeAPIKey, BaseURL: raw, From: "conveyor@example.test", TLSConfig: server.Client().Transport.(*http.Transport).TLSClientConfig})
		if err == nil || sender != nil {
			t.Fatalf("refused endpoint case %d was accepted", index)
		}
		message := err.Error()
		if message != errUnsafeResendBaseURL.Error() {
			t.Fatalf("refused endpoint case %d has an unexpected refusal message", index)
		}
		for _, part := range []string{strings.TrimSpace(raw), hostPort, "host.example", "api.resend.com", fakeAPIKey, "user@", "user:pass", ":abc", "65536", "99999", "[::1]"} {
			if strings.Contains(message, part) {
				t.Fatalf("refused endpoint case %d repeats part of the value", index)
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("refused endpoints received %d requests", hits.Load())
	}
}

// jsonFieldDiff names the expected top-level fields that differ, never their
// values, and labels every unexpected field unknown.
func jsonFieldDiff(got, want map[string]any) []string {
	var fields []string
	for key := range want {
		if !reflect.DeepEqual(got[key], want[key]) {
			fields = append(fields, key)
		}
	}
	for key := range got {
		if _, ok := want[key]; !ok {
			// A key the test did not expect is a value the code under test
			// produced, so it is printed only as a fixed label.
			fields = append(fields, "unknown")
		}
	}
	return fields
}
