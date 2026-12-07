package dispatch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
)

// The email_send worker (req-outbound-email AC-3.1; component-email-delivery
// invariant 8, State and failure). These tests run the registration that
// Dispatcher.Registrations returns on a real logqueue runtime over the memory
// log, and read each outcome from the job stream.
//
// Test output rule: the job holds an address, a subject, a body, headers, an
// idempotency key, and a recipient ID, and the worker's log lines and stored
// errors are under test. No failure message prints any of them, a log line,
// a stored error, or an error value. Messages hold fixed text, labels,
// counts, durations, and booleans only.

// Secret markers. Each one is in a field the worker must never log or store
// in an outcome.
const (
	secretAddress   = "person.secret@example.test"
	secretSubject   = "subject-secret"
	secretText      = "body-secret"
	secretHTML      = "html-secret"
	secretHeader    = "header-secret"
	secretKey       = "key-secret-1"
	secretRecipient = "user-secret"
	secretWrapper   = "wrapper-secret"
	secretProvider  = "provider-reply-secret"
)

var emailSecrets = []string{"person.secret", secretSubject, secretText, secretHTML, secretHeader, secretKey, secretRecipient, secretWrapper, secretProvider, "test-api-key"}

func emailArgs() queue.EmailSendArgs {
	return queue.EmailSendArgs{
		WorkspaceID:    "ws",
		IdempotencyKey: secretKey,
		To:             secretAddress,
		Subject:        secretSubject,
		Text:           secretText,
		HTML:           "<p>" + secretHTML + "</p>",
		ReplyTo:        "reply@example.test",
		Headers:        map[string]string{"X-Conveyor-Test": secretHeader},
	}
}

// fakeSender records every message and answers from results in order; the
// last result repeats.
type fakeSender struct {
	mu      sync.Mutex
	msgs    []mailer.Message
	results []error
	// onSend, when set, runs before the answer.
	onSend func()
}

func (s *fakeSender) Send(_ context.Context, msg mailer.Message) (mailer.Receipt, error) {
	s.mu.Lock()
	s.msgs = append(s.msgs, msg)
	var err error
	if n := len(s.results); n > 0 {
		err = s.results[min(len(s.msgs)-1, n-1)]
	}
	onSend := s.onSend
	s.mu.Unlock()
	if onSend != nil {
		onSend()
	}
	if err != nil {
		return mailer.Receipt{}, err
	}
	return mailer.Receipt{Provider: mailer.ProviderResend, MessageID: "id"}, nil
}

func (s *fakeSender) sent() []mailer.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mailer.Message(nil), s.msgs...)
}

// logCapture keeps the worker's log lines for assertions. It never prints
// them.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) logf(format string, args ...any) {
	c.mu.Lock()
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
	c.mu.Unlock()
}

func (c *logCapture) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

// steppingClock moves one hour on every reading, in whole microseconds. Every
// scheduled retry or snooze is therefore due at the runtime's next reading,
// so a test runs all six attempts at once, and an outcome's next time minus
// its event time is exactly the delay the worker or the registration chose.
type steppingClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *steppingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(time.Hour)
	return c.at
}

type emailHarness struct {
	log      *logqueue.NotifyingLog
	rt       *logqueue.Runtime
	clock    *steppingClock
	logs     *logCapture
	internal atomic.Int32
}

func newEmailHarness(t *testing.T, sender mailer.Sender, check func(context.Context, string, []string) (bool, error)) *emailHarness {
	t.Helper()
	h := &emailHarness{
		log:   logqueue.Notify(memlog.New(), changes.NewHub()),
		clock: &steppingClock{at: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)},
		logs:  &logCapture{},
	}
	d := &Dispatcher{MailSender: sender, CheckEmailRecipient: check, emailLogf: h.logs.logf}
	var email *queue.Registration
	for _, registration := range d.Registrations(&ShutdownMarker{}) {
		if registration.Kind == "email_send" {
			email = &registration
		}
	}
	if email == nil {
		t.Fatal("no email_send registration")
	}
	h.rt = logqueue.NewRuntime(h.log, logqueue.Options{
		Workspaces: []string{"ws"}, WorkerID: "test", Now: h.clock.Now,
		// The runtime's own lines can name the job's stream, which holds the
		// idempotency key, so they are counted, never printed.
		Logf: func(string, ...any) { h.internal.Add(1) },
	})
	h.rt.Register(*email)
	if err := h.rt.Start(context.Background()); err != nil {
		t.Fatal("runtime did not start")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.rt.StopAndCancel(ctx)
	})
	return h
}

func (h *emailHarness) enqueue(t *testing.T, args queue.EmailSendArgs) {
	t.Helper()
	inserted, err := logqueue.Enqueue(context.Background(), h.log, "ws", args.Kind(), args.UniqueKey(), args, queue.EmailSendMaxAttempts, h.clock.Now())
	if err != nil || !inserted {
		t.Fatalf("enqueue inserted=%t failed=%t", inserted, err != nil)
	}
}

// outcome is one job stream event after the enqueue.
type outcome struct {
	kind    string
	attempt int
	err     string
	// delay is next_at or until minus the event time.
	delay time.Duration
}

// finish waits for the job of key to complete or discard and returns its
// stream after the enqueue.
func (h *emailHarness) finish(t *testing.T, key string) []outcome {
	t.Helper()
	stream := logqueue.StreamFor("email_send", key)
	deadline := time.Now().Add(10 * time.Second)
	for {
		job, err := logqueue.Load(context.Background(), h.log, "ws", stream)
		if err != nil {
			t.Fatal("job stream did not load")
		}
		if job.State == logqueue.StateCompleted || job.State == logqueue.StateDiscarded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job state=%s after 10s", job.State)
		}
		time.Sleep(5 * time.Millisecond)
	}
	events, err := h.log.Read(context.Background(), "ws", stream, 0, 0)
	if err != nil {
		t.Fatal("job stream did not read")
	}
	var out []outcome
	for _, event := range events[1:] {
		item := outcome{kind: event.Kind}
		switch event.Kind {
		case logqueue.KindClaimed:
			var p jobindex.ClaimedPayload
			if json.Unmarshal(event.Payload, &p) != nil {
				t.Fatal("claim payload does not decode")
			}
			item.attempt = p.Attempt
		default:
			var p jobindex.OutcomePayload
			if json.Unmarshal(event.Payload, &p) != nil {
				t.Fatal("outcome payload does not decode")
			}
			item.attempt, item.err = p.Attempt, p.Error
			switch {
			case !p.NextAt.IsZero():
				item.delay = p.NextAt.Sub(event.At)
			case !p.Until.IsZero():
				item.delay = p.Until.Sub(event.At)
			}
		}
		out = append(out, item)
	}
	return out
}

// kinds lists the outcome kinds, which are fixed labels.
func kinds(outcomes []outcome) []string {
	var out []string
	for _, item := range outcomes {
		out = append(out, item.kind)
	}
	return out
}

// assertNoSecrets checks every log line and every stored error.
func assertNoSecrets(t *testing.T, h *emailHarness, outcomes []outcome) {
	t.Helper()
	for i, line := range h.logs.all() {
		for _, secret := range emailSecrets {
			if strings.Contains(line, secret) {
				t.Fatalf("log line %d holds a secret marker", i)
			}
		}
	}
	for i, item := range outcomes {
		for _, secret := range emailSecrets {
			if strings.Contains(item.err, secret) {
				t.Fatalf("outcome %d (%s) stores a secret marker", i, item.kind)
			}
		}
	}
}

func linesWith(lines []string, part string) int {
	count := 0
	for _, line := range lines {
		if strings.Contains(line, part) {
			count++
		}
	}
	return count
}

func permanentError() error {
	return &mailer.SendError{Provider: mailer.ProviderResend, Class: mailer.Permanent, Reason: "the provider refused the message", HTTPStatus: 422}
}

func transientError() error {
	return &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Transient, Reason: "the provider had a server error", SMTPCode: 421}
}

func TestEmailSendSendsTheMessageWithItsKey(t *testing.T) {
	sender := &fakeSender{}
	h := newEmailHarness(t, sender, nil)
	args := emailArgs()
	h.enqueue(t, args)
	outcomes := h.finish(t, args.IdempotencyKey)
	if got := kinds(outcomes); !reflect.DeepEqual(got, []string{"job.claimed", "job.completed"}) {
		t.Fatalf("outcomes=%v", got)
	}
	sent := sender.sent()
	if len(sent) != 1 {
		t.Fatalf("sends=%d, want 1", len(sent))
	}
	want := mailer.Message{To: args.To, Subject: args.Subject, Text: args.Text, HTML: args.HTML, ReplyTo: args.ReplyTo, Headers: args.Headers, IdempotencyKey: args.IdempotencyKey}
	if !reflect.DeepEqual(sent[0], want) {
		t.Fatal("the sent message differs from the job's arguments")
	}
	if n := len(h.logs.all()); n != 0 {
		t.Fatalf("a sent email wrote %d log lines", n)
	}
}

func TestEmailSendDisabledCompletesWithOneLogLine(t *testing.T) {
	h := newEmailHarness(t, nil, func(context.Context, string, []string) (bool, error) {
		t.Error("the recipient check ran with mail disabled")
		return true, nil
	})
	args := emailArgs()
	args.RecipientUserID = secretRecipient
	h.enqueue(t, args)
	outcomes := h.finish(t, args.IdempotencyKey)
	if got := kinds(outcomes); !reflect.DeepEqual(got, []string{"job.claimed", "job.completed"}) {
		t.Fatalf("outcomes=%v", got)
	}
	lines := h.logs.all()
	if len(lines) != 1 || linesWith(lines, "mail delivery is disabled") != 1 || linesWith(lines, "workspace=ws") != 1 {
		t.Fatalf("log lines=%d, want one disabled line naming the workspace", len(lines))
	}
	assertNoSecrets(t, h, outcomes)
}

func TestEmailSendPermanentFailureCompletesWithNoRetry(t *testing.T) {
	// The classified error arrives wrapped in text the worker must not keep.
	sender := &fakeSender{results: []error{fmt.Errorf("%s: %w", secretWrapper, permanentError())}}
	h := newEmailHarness(t, sender, nil)
	args := emailArgs()
	h.enqueue(t, args)
	outcomes := h.finish(t, args.IdempotencyKey)
	if got := kinds(outcomes); !reflect.DeepEqual(got, []string{"job.claimed", "job.completed"}) {
		t.Fatalf("outcomes=%v, want one attempt that completes", got)
	}
	if outcomes[1].attempt != 1 {
		t.Fatalf("completed attempt=%d, want 1", outcomes[1].attempt)
	}
	if n := len(sender.sent()); n != 1 {
		t.Fatalf("sends=%d, want 1", n)
	}
	lines := h.logs.all()
	if len(lines) != 1 {
		t.Fatalf("log lines=%d, want 1", len(lines))
	}
	for _, part := range []string{"refused the email permanently", "recipient_domain=example.test", "provider=resend", "permanent", "HTTP 422"} {
		if !strings.Contains(lines[0], part) {
			t.Fatalf("the permanent failure line lacks %q", part)
		}
	}
	assertNoSecrets(t, h, outcomes)
}

// TestEmailSendTransientFailuresBackOffThenDiscard: six counted attempts, 10,
// 20, 40, 80, and 160 seconds apart, then the queue's discard with the
// classified text and one final log line.
func TestEmailSendTransientFailuresBackOffThenDiscard(t *testing.T) {
	cases := []struct {
		name string
		err  error
		// stored is the error text each failure keeps.
		stored   string
		provider string
	}{
		{name: "classified", err: fmt.Errorf("%s: %w", secretWrapper, transientError()), stored: transientError().Error(), provider: "provider=smtp"},
		{name: "unclassified", err: errors.New(secretProvider), stored: errEmailSendUnclassified.Error(), provider: "provider=unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeSender{results: []error{tc.err}}
			h := newEmailHarness(t, sender, nil)
			args := emailArgs()
			h.enqueue(t, args)
			outcomes := h.finish(t, args.IdempotencyKey)
			var failed []time.Duration
			attempts := 0
			for _, item := range outcomes {
				switch item.kind {
				case logqueue.KindClaimed:
					attempts++
					if item.attempt != attempts {
						t.Fatalf("claim %d ran attempt %d", attempts, item.attempt)
					}
				case logqueue.KindFailed:
					failed = append(failed, item.delay)
				}
				if item.kind != logqueue.KindClaimed && item.err != tc.stored {
					t.Fatalf("%s stores another error text", item.kind)
				}
			}
			want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second}
			if !reflect.DeepEqual(failed, want) {
				t.Fatalf("retry delays=%v, want %v", failed, want)
			}
			last := outcomes[len(outcomes)-1]
			if attempts != 6 || last.kind != logqueue.KindDiscarded || last.attempt != 6 {
				t.Fatalf("attempts=%d last=%s at attempt %d, want a discard after attempt 6", attempts, last.kind, last.attempt)
			}
			if n := len(sender.sent()); n != 6 {
				t.Fatalf("sends=%d, want 6", n)
			}
			lines := h.logs.all()
			if len(lines) != 1 || linesWith(lines, "the last attempt failed") != 1 || linesWith(lines, tc.provider) != 1 || linesWith(lines, "recipient_domain=example.test") != 1 {
				t.Fatalf("log lines=%d, want one final line with the domain and provider", len(lines))
			}
			assertNoSecrets(t, h, outcomes)
		})
	}
}

func TestEmailSendRetryDelayIsBounded(t *testing.T) {
	var delay func(int) time.Duration
	for _, registration := range (&Dispatcher{}).Registrations(&ShutdownMarker{}) {
		if registration.Kind == "email_send" {
			delay = registration.RetryDelay
		}
	}
	if delay == nil {
		t.Fatal("email_send registers no retry delay")
	}
	for attempt, want := range map[int]time.Duration{
		1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second, 4: 80 * time.Second, 5: 160 * time.Second,
		6: 5 * time.Minute, 7: 5 * time.Minute, 40: 5 * time.Minute,
	} {
		if got := delay(attempt); got != want {
			t.Fatalf("attempt %d delay=%s, want %s", attempt, got, want)
		}
	}
}

// TestEmailSnoozeBounds: the worker honors a Retry-After wait from 1 second
// to 5 minutes inclusive, and no other.
func TestEmailSnoozeBounds(t *testing.T) {
	for _, tc := range []struct {
		delay time.Duration
		ok    bool
		want  bool
	}{
		{delay: time.Second, ok: true, want: true},
		{delay: time.Second + time.Nanosecond, ok: true, want: true},
		{delay: 90 * time.Second, ok: true, want: true},
		{delay: 5 * time.Minute, ok: true, want: true},
		{delay: time.Second - time.Nanosecond, ok: true},
		{delay: 0, ok: true},
		{delay: -time.Second, ok: true},
		{delay: 5*time.Minute + time.Nanosecond, ok: true},
		{delay: time.Hour, ok: true},
		{delay: 30 * time.Second, ok: false},
	} {
		got, ok := emailSnooze(tc.delay, tc.ok)
		if ok != tc.want || (ok && got != tc.delay) {
			t.Fatalf("delay %s present=%t: honored=%t, want %t", tc.delay, tc.ok, ok, tc.want)
		}
	}
}

// resendServer is a local TLS Resend endpoint. answer gives each call's
// status and Retry-After header; 200 answers carry a message ID.
func resendServer(t *testing.T, answer func(call int) (int, string)) (mailer.Sender, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status, retryAfter := answer(int(calls.Add(1)))
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"id":"email-id"}`))
			return
		}
		_, _ = w.Write([]byte(`{"message":"` + secretProvider + `"}`))
	}))
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	sender, err := mailer.NewResend(mailer.ResendConfig{
		APIKey: "test-api-key", BaseURL: server.URL, From: "Conveyor <noreply@example.test>",
		TLSConfig: &tls.Config{RootCAs: roots},
	})
	if err != nil {
		t.Fatal("resend sender did not build")
	}
	return sender, &calls
}

// TestEmailSendRetryAfter: an HTTP 429 that asks for 1 second to 5 minutes
// snoozes for exactly that wait and uses no attempt. Any other answer is an
// ordinary counted failure at the 10-second first delay.
func TestEmailSendRetryAfter(t *testing.T) {
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	cases := []struct {
		name       string
		retryAfter string
		// snooze is the honored wait; zero means a counted failure.
		snooze time.Duration
	}{
		{name: "one second", retryAfter: "1", snooze: time.Second},
		{name: "two minutes", retryAfter: "120", snooze: 2 * time.Minute},
		{name: "five minutes", retryAfter: "300", snooze: 5 * time.Minute},
		{name: "just over five minutes", retryAfter: "301"},
		{name: "an hour", retryAfter: "3600"},
		{name: "zero", retryAfter: "0"},
		{name: "missing", retryAfter: ""},
		{name: "malformed", retryAfter: "soon"},
		{name: "past date", retryAfter: past},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender, calls := resendServer(t, func(call int) (int, string) {
				if call == 1 {
					return http.StatusTooManyRequests, tc.retryAfter
				}
				return http.StatusOK, ""
			})
			h := newEmailHarness(t, sender, nil)
			args := emailArgs()
			h.enqueue(t, args)
			outcomes := h.finish(t, args.IdempotencyKey)
			got := kinds(outcomes)
			if tc.snooze > 0 {
				if !reflect.DeepEqual(got, []string{"job.claimed", "job.snoozed", "job.claimed", "job.completed"}) {
					t.Fatalf("outcomes=%v, want a snooze then a send", got)
				}
				if outcomes[1].delay != tc.snooze {
					t.Fatalf("snooze=%s, want %s", outcomes[1].delay, tc.snooze)
				}
				if outcomes[2].attempt != 1 {
					t.Fatalf("the send after the snooze ran attempt %d, want 1", outcomes[2].attempt)
				}
			} else {
				if !reflect.DeepEqual(got, []string{"job.claimed", "job.failed", "job.claimed", "job.completed"}) {
					t.Fatalf("outcomes=%v, want a counted failure then a send", got)
				}
				if outcomes[1].delay != 10*time.Second || outcomes[2].attempt != 2 {
					t.Fatalf("failure delay=%s next attempt=%d, want 10s and 2", outcomes[1].delay, outcomes[2].attempt)
				}
				if !strings.Contains(outcomes[1].err, "HTTP 429") {
					t.Fatal("the counted failure does not keep the classified text")
				}
			}
			if calls.Load() != 2 {
				t.Fatalf("provider calls=%d, want 2", calls.Load())
			}
			if n := len(h.logs.all()); n != 0 {
				t.Fatalf("log lines=%d, want none", n)
			}
			assertNoSecrets(t, h, outcomes)
		})
	}
}

// TestEmailSendRepeatedRetryAfterOnTheLastAttempt: five server errors use
// five attempts, then repeated 429 waits on attempt six snooze each time and
// never discard, and the send that follows completes on attempt six.
func TestEmailSendRepeatedRetryAfterOnTheLastAttempt(t *testing.T) {
	sender, calls := resendServer(t, func(call int) (int, string) {
		switch {
		case call <= 5:
			return http.StatusServiceUnavailable, ""
		case call <= 9:
			return http.StatusTooManyRequests, "2"
		}
		return http.StatusOK, ""
	})
	h := newEmailHarness(t, sender, nil)
	args := emailArgs()
	h.enqueue(t, args)
	outcomes := h.finish(t, args.IdempotencyKey)
	counts := map[string]int{}
	for _, item := range outcomes {
		counts[item.kind]++
		if item.kind == logqueue.KindSnoozed && (item.attempt != 6 || item.delay != 2*time.Second) {
			t.Fatalf("snooze at attempt %d for %s, want attempt 6 for 2s", item.attempt, item.delay)
		}
	}
	last := outcomes[len(outcomes)-1]
	if counts[logqueue.KindFailed] != 5 || counts[logqueue.KindSnoozed] != 4 || counts[logqueue.KindDiscarded] != 0 || last.kind != logqueue.KindCompleted || last.attempt != 6 {
		t.Fatalf("failed=%d snoozed=%d discarded=%d last=%s at %d", counts[logqueue.KindFailed], counts[logqueue.KindSnoozed], counts[logqueue.KindDiscarded], last.kind, last.attempt)
	}
	if calls.Load() != 10 {
		t.Fatalf("provider calls=%d, want 10", calls.Load())
	}
	assertNoSecrets(t, h, outcomes)
}

// recipientCheck records each call and the sends seen before it.
type recipientCheck struct {
	mu     sync.Mutex
	calls  []checkCall
	sender *fakeSender
	answer func(call int) (bool, error)
}

type checkCall struct {
	user       string
	workspaces []string
	sendsSoFar int
}

func (c *recipientCheck) check(_ context.Context, user string, workspaces []string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, checkCall{user: user, workspaces: append([]string(nil), workspaces...), sendsSoFar: len(c.sender.sent())})
	return c.answer(len(c.calls))
}

func (c *recipientCheck) all() []checkCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]checkCall(nil), c.calls...)
}

func TestEmailSendRecipientCheck(t *testing.T) {
	readFailure := errors.New(secretProvider)
	cases := []struct {
		name       string
		seam       bool
		recipient  string
		workspaces []string
		results    []error
		answer     func(call int) (bool, error)
		// wantChecks and wantSends count calls; wantLast is the final kind.
		wantChecks int
		wantSends  int
		wantLast   string
		wantLog    string
	}{
		{name: "no seam", recipient: secretRecipient, wantSends: 1, wantLast: logqueue.KindCompleted},
		{name: "no recipient", seam: true, wantSends: 1, wantLast: logqueue.KindCompleted},
		{name: "allowed", seam: true, recipient: secretRecipient, workspaces: []string{"ws", "ws-2", "ws-3"}, wantChecks: 1, wantSends: 1, wantLast: logqueue.KindCompleted},
		{name: "allowed with no workspaces", seam: true, recipient: secretRecipient, wantChecks: 1, wantSends: 1, wantLast: logqueue.KindCompleted},
		{name: "refused", seam: true, recipient: secretRecipient, workspaces: []string{"ws"}, answer: func(int) (bool, error) { return false, nil }, wantChecks: 1, wantLast: logqueue.KindCompleted, wantLog: "the recipient check refused"},
		{name: "read error then allowed", seam: true, recipient: secretRecipient, workspaces: []string{"ws"}, answer: func(call int) (bool, error) {
			if call == 1 {
				return true, readFailure
			}
			return true, nil
		}, wantChecks: 2, wantSends: 1, wantLast: logqueue.KindCompleted},
		{name: "read error until exhaustion", seam: true, recipient: secretRecipient, workspaces: []string{"ws"}, answer: func(int) (bool, error) { return false, readFailure }, wantChecks: 6, wantLast: logqueue.KindDiscarded, wantLog: "the last attempt failed"},
		{name: "checked before each attempt", seam: true, recipient: secretRecipient, workspaces: []string{"ws", "ws-2"}, results: []error{transientError(), nil}, wantChecks: 2, wantSends: 2, wantLast: logqueue.KindCompleted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeSender{results: tc.results}
			answer := tc.answer
			if answer == nil {
				answer = func(int) (bool, error) { return true, nil }
			}
			check := &recipientCheck{sender: sender, answer: answer}
			var seam func(context.Context, string, []string) (bool, error)
			if tc.seam {
				seam = check.check
			}
			h := newEmailHarness(t, sender, seam)
			args := emailArgs()
			args.RecipientUserID = tc.recipient
			args.RecipientWorkspaceIDs = tc.workspaces
			h.enqueue(t, args)
			outcomes := h.finish(t, args.IdempotencyKey)
			calls := check.all()
			if len(calls) != tc.wantChecks || len(sender.sent()) != tc.wantSends {
				t.Fatalf("checks=%d sends=%d, want %d and %d", len(calls), len(sender.sent()), tc.wantChecks, tc.wantSends)
			}
			for i, call := range calls {
				if call.user != tc.recipient || !reflect.DeepEqual(call.workspaces, tc.workspaces) {
					t.Fatalf("check %d did not get the job's recipient and every named workspace", i)
				}
				// Each check runs before the send of its own attempt.
				if call.sendsSoFar > i {
					t.Fatalf("check %d ran after %d sends", i, call.sendsSoFar)
				}
			}
			if last := outcomes[len(outcomes)-1]; last.kind != tc.wantLast {
				t.Fatalf("last outcome=%s, want %s", last.kind, tc.wantLast)
			}
			for _, item := range outcomes {
				if item.kind == logqueue.KindFailed || item.kind == logqueue.KindDiscarded {
					if item.err != errEmailRecipientCheck.Error() && item.err != transientError().Error() {
						t.Fatalf("%s stores an unexpected error text", item.kind)
					}
				}
			}
			lines := h.logs.all()
			if tc.wantLog == "" && len(lines) != 0 {
				t.Fatalf("log lines=%d, want none", len(lines))
			}
			if tc.wantLog != "" && (len(lines) != 1 || linesWith(lines, tc.wantLog) != 1) {
				t.Fatalf("log lines=%d, want one line about the outcome", len(lines))
			}
			assertNoSecrets(t, h, outcomes)
		})
	}
}

// TestEmailSendInvalidJobDataNeverSends: data that is not an email job fails
// with a fixed error until the queue discards it.
func TestEmailSendInvalidJobDataNeverSends(t *testing.T) {
	sender := &fakeSender{}
	h := newEmailHarness(t, sender, nil)
	ctx := context.Background()
	for i, raw := range []json.RawMessage{
		json.RawMessage(`{"workspace_id":"ws","idempotency_key":"","to":"` + secretAddress + `"}`),
		json.RawMessage(`{"workspace_id":"ws","idempotency_key":7}`),
	} {
		key := fmt.Sprintf("invalid-%d", i)
		if inserted, err := logqueue.Enqueue(ctx, h.log, "ws", "email_send", key, raw, queue.EmailSendMaxAttempts, h.clock.Now()); err != nil || !inserted {
			t.Fatalf("case %d enqueue inserted=%t failed=%t", i, inserted, err != nil)
		}
		outcomes := h.finish(t, key)
		last := outcomes[len(outcomes)-1]
		if last.kind != logqueue.KindDiscarded || last.err != errEmailJobInvalid.Error() {
			t.Fatalf("case %d last=%s fixed_error=%t, want a discard with the fixed error", i, last.kind, last.err == errEmailJobInvalid.Error())
		}
		assertNoSecrets(t, h, outcomes)
	}
	if n := len(sender.sent()); n != 0 {
		t.Fatalf("sends=%d, want none", n)
	}
}

// TestEmailSendDuplicateEnqueueCollapsesWhileActive: a second enqueue of the
// same key while the first job is active inserts nothing, and the key can
// enqueue again once the job completes.
func TestEmailSendDuplicateEnqueueCollapsesWhileActive(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	sender := &fakeSender{onSend: func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}}
	h := newEmailHarness(t, sender, nil)
	args := emailArgs()
	h.enqueue(t, args)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the send never started")
	}
	inserted, err := logqueue.Enqueue(context.Background(), h.log, "ws", args.Kind(), args.UniqueKey(), args, queue.EmailSendMaxAttempts, h.clock.Now())
	if err != nil || inserted {
		t.Fatalf("duplicate inserted=%t failed=%t, want suppressed", inserted, err != nil)
	}
	close(release)
	h.finish(t, args.IdempotencyKey)
	h.enqueue(t, args)
	h.finish(t, args.IdempotencyKey)
	if n := len(sender.sent()); n != 2 {
		t.Fatalf("sends=%d, want one per generation", n)
	}
}

// TestRecipientDomainAndProviderLabels: the log names only a safe lower-case
// domain and a known provider label; every other value is unknown.
func TestRecipientDomainAndProviderLabels(t *testing.T) {
	for _, tc := range []struct {
		to   string
		want string
	}{
		{to: "person@example.test", want: "example.test"},
		{to: "Person <person@Mail.Example.TEST>", want: "mail.example.test"},
		{to: "a@sub-domain.example.test", want: "sub-domain.example.test"},
		{to: "a@b@c.example.test", want: emailUnknown},
		{to: "no-at-sign", want: emailUnknown},
		{to: "", want: emailUnknown},
		{to: "a@", want: emailUnknown},
		{to: "a@exa\nmple.test", want: emailUnknown},
		{to: "a@exa mple.test", want: emailUnknown},
		{to: "a@[192.0.2.1]", want: emailUnknown},
		{to: "a@exämple.test", want: emailUnknown},
		{to: "a@example.test, b@example.test", want: emailUnknown},
		{to: "a@" + strings.Repeat("a", 254), want: emailUnknown},
	} {
		if got := recipientDomain(tc.to); got != tc.want {
			// The inputs are fixtures, but only the match is reported.
			t.Fatalf("a recipient domain case gave the wrong label (want %s)", tc.want)
		}
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{err: &mailer.SendError{Provider: mailer.ProviderResend, Class: mailer.Permanent}, want: "resend"},
		{err: fmt.Errorf("wrapped: %w", &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Transient}), want: "smtp"},
		{err: &mailer.SendError{Provider: "other\nprovider", Class: mailer.Permanent}, want: emailUnknown},
		{err: &mailer.SendError{Class: mailer.Permanent}, want: emailUnknown},
		{err: errors.New("plain"), want: emailUnknown},
	} {
		if got := emailProvider(tc.err); got != tc.want {
			t.Fatalf("provider label=%s, want %s", got, tc.want)
		}
	}
}

var _ eventlog.Store = (*logqueue.NotifyingLog)(nil)

// TestEmailSendRegistrationHidesKeyInLogs: the real email_send registration
// keeps its idempotency key out of the queue runtime's own log lines, and no
// other registration does (component-email-delivery invariant 8). The logqueue
// tests prove what the flag changes.
func TestEmailSendRegistrationHidesKeyInLogs(t *testing.T) {
	hidden := 0
	for _, registration := range (&Dispatcher{}).Registrations(&ShutdownMarker{}) {
		if !registration.HideKeyInLogs {
			continue
		}
		hidden++
		if registration.Kind != "email_send" {
			t.Fatal("a registration other than email_send hides its key")
		}
	}
	if hidden != 1 {
		t.Fatalf("registrations that hide their key=%d, want 1", hidden)
	}
}
