package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const webhookTestSecret = "receiver-webhook-secret-material-0123456789"

type fakeWebhookApplier struct {
	mu         sync.Mutex
	deliveries []github.WebhookDelivery
}

func (f *fakeWebhookApplier) Submit(delivery github.WebhookDelivery) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliveries = append(f.deliveries, delivery)
}

func (f *fakeWebhookApplier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deliveries)
}

// captureLog sends the standard logger, which the router's access log and
// the receiver write to, into a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	writer := lockedWriter{mu: &mu, buf: &buf}
	previous := log.Writer()
	log.SetOutput(writer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func newWebhookReceiverFixture(t *testing.T) (*Server, store.Backend, *fakeWebhookApplier) {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	for _, workspace := range []string{"demo", "plain"} {
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, workspace), &config.Config{Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 7, AppSlug: "conveyor-demo", ClientID: "client"}, PrivateKey: "receiver-app-private-key", WebhookSecret: webhookTestSecret}
	if _, err := st.StoreWorkspaceGitHubApp(ctx, "demo", app); err != nil {
		t.Fatal(err)
	}
	// "plain" has an App and no webhook secret.
	app.WebhookSecret = ""
	if _, err := st.StoreWorkspaceGitHubApp(ctx, "plain", app); err != nil {
		t.Fatal(err)
	}
	applier := &fakeWebhookApplier{}
	server := NewServer(st)
	server.GitHubWebhookApplier = applier
	return server, st, applier
}

func signWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func postWebhook(server *Server, workspace, signature, delivery, event string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook/"+workspace, bytes.NewReader(body))
	if signature != "" {
		req.Header.Set("X-Hub-Signature-256", signature)
	}
	if delivery != "" {
		req.Header.Set("X-GitHub-Delivery", delivery)
	}
	if event != "" {
		req.Header.Set("X-GitHub-Event", event)
	}
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	return w
}

// TestGitHubWebhookRefusesUnsignedDeliveriesBeforeParsing: a missing,
// malformed, wrong-algorithm, or wrong signature, an unknown workspace, and
// a workspace without a secret each answer 401 for a body that is not even
// JSON, so the receiver refuses before parsing, records no delivery, and
// submits nothing (req-quiet-idle-runtime AC-3.2; component-http-api,
// GitHub webhook receiver).
func TestGitHubWebhookRefusesUnsignedDeliveriesBeforeParsing(t *testing.T) {
	server, st, applier := newWebhookReceiverFixture(t)
	body := []byte("{not json")
	wrong := signWebhook("another-secret", body)
	valid := signWebhook(webhookTestSecret, body)
	cases := []struct{ name, workspace, signature string }{
		{"missing signature", "demo", ""},
		{"malformed hex", "demo", "sha256=zz"},
		{"truncated digest", "demo", valid[:len(valid)-2]},
		{"sha1 signature", "demo", "sha1=" + strings.TrimPrefix(valid, "sha256=")},
		{"wrong secret", "demo", wrong},
		{"unknown workspace", "absent", valid},
		{"workspace without a secret", "plain", signWebhook("", body)},
	}
	for _, tc := range cases {
		w := postWebhook(server, tc.workspace, tc.signature, "delivery-"+tc.name, "pull_request", body)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "invalid_signature") {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body.String())
		}
	}
	if applier.count() != 0 {
		t.Fatalf("refused deliveries submitted %d", applier.count())
	}
	for _, workspace := range []string{"demo", "plain"} {
		status, err := st.GitHubWebhookStatus(store.WithWorkspace(t.Context(), workspace), workspace)
		if err != nil || status.HasWebhookDelivery() {
			t.Fatalf("%s recorded a refused delivery: %+v err=%v", workspace, status, err)
		}
	}
}

// TestGitHubWebhookAcceptsOnceAndRefusesDuplicates: a signed delivery
// answers 202 and reaches the applier once with its workspace, ID, event,
// and raw body; the same delivery ID again answers 200 and applies nothing
// (req-quiet-idle-runtime AC-3.3). Missing delivery headers answer 400, an
// oversized body 413, and a receiver without an applier 503, each
// recording nothing.
func TestGitHubWebhookAcceptsOnceAndRefusesDuplicates(t *testing.T) {
	server, st, applier := newWebhookReceiverFixture(t)
	body := []byte(`{"action":"closed","pull_request":{"number":1}}`)
	signature := signWebhook(webhookTestSecret, body)
	if w := postWebhook(server, "demo", signature, "", "pull_request", body); w.Code != http.StatusBadRequest {
		t.Fatalf("missing delivery ID: %d", w.Code)
	}
	if w := postWebhook(server, "demo", signature, "delivery-1", "", body); w.Code != http.StatusBadRequest {
		t.Fatalf("missing event: %d", w.Code)
	}
	demo := store.WithWorkspace(t.Context(), "demo")
	if status, err := st.GitHubWebhookStatus(demo, "demo"); err != nil || status.HasWebhookDelivery() {
		t.Fatalf("a delivery without headers was recorded: %+v err=%v", status, err)
	}
	w := postWebhook(server, "demo", signature, "delivery-1", "pull_request", body)
	if w.Code != http.StatusAccepted {
		t.Fatalf("signed delivery: %d %s", w.Code, w.Body.String())
	}
	if applier.count() != 1 {
		t.Fatalf("submitted %d", applier.count())
	}
	got := applier.deliveries[0]
	if got.Workspace != "demo" || got.ID != "delivery-1" || got.Event != "pull_request" || !bytes.Equal(got.Body, body) || got.ReceivedAt.IsZero() {
		t.Fatalf("delivery=%+v", got)
	}
	status, err := st.GitHubWebhookStatus(demo, "demo")
	if err != nil || !status.HasWebhookDelivery() {
		t.Fatalf("accepted delivery not recorded: %+v err=%v", status, err)
	}
	if w = postWebhook(server, "demo", signature, "delivery-1", "pull_request", body); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "duplicate") {
		t.Fatalf("duplicate: %d %s", w.Code, w.Body.String())
	}
	if applier.count() != 1 {
		t.Fatalf("duplicate submitted: %d", applier.count())
	}
	large := bytes.Repeat([]byte("x"), maxGitHubWebhookBody+1)
	if w = postWebhook(server, "demo", signWebhook(webhookTestSecret, large), "delivery-large", "push", large); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: %d", w.Code)
	}
	server.GitHubWebhookApplier = nil
	if w = postWebhook(server, "demo", signature, "delivery-2", "pull_request", body); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no applier: %d", w.Code)
	}
	if applier.count() != 1 {
		t.Fatalf("submitted %d", applier.count())
	}
}

// TestGitHubWebhookAcceptsDeploymentStatusOnce: the unchanged receiver
// accepts a signed deployment_status delivery, hands it to the applier once,
// refuses an unsigned one, and answers a duplicate without applying it
// (feature-production-feedback-live FB-4; component-runtime, GitHub webhook
// receiver).
func TestGitHubWebhookAcceptsDeploymentStatusOnce(t *testing.T) {
	server, _, applier := newWebhookReceiverFixture(t)
	body := []byte(`{"action":"created","deployment_status":{"state":"success","environment":"production","created_at":"2026-11-26T09:30:00Z"},"deployment":{"sha":"5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2"},"repository":{"full_name":"acme/app"}}`)
	if w := postWebhook(server, "demo", signWebhook("wrong-secret", body), "deploy-1", "deployment_status", body); w.Code != http.StatusUnauthorized || applier.count() != 0 {
		t.Fatalf("unsigned deployment report: %d submitted=%d", w.Code, applier.count())
	}
	signature := signWebhook(webhookTestSecret, body)
	if w := postWebhook(server, "demo", signature, "deploy-1", "deployment_status", body); w.Code != http.StatusAccepted {
		t.Fatalf("signed deployment report: %d %s", w.Code, w.Body.String())
	}
	if applier.count() != 1 || applier.deliveries[0].Event != "deployment_status" || applier.deliveries[0].Workspace != "demo" || !bytes.Equal(applier.deliveries[0].Body, body) {
		t.Fatalf("deliveries=%+v", applier.deliveries)
	}
	if w := postWebhook(server, "demo", signature, "deploy-1", "deployment_status", body); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "duplicate") || applier.count() != 1 {
		t.Fatalf("duplicate deployment report: %d %s submitted=%d", w.Code, w.Body.String(), applier.count())
	}
}

// TestGitHubWebhookNeverEmitsSecret: across refused, accepted, and
// duplicate deliveries, no log line, response, or workspace event carries
// the webhook secret (component-identity-membership, The webhook secret).
func TestGitHubWebhookNeverEmitsSecret(t *testing.T) {
	logs := captureLog(t)
	server, st, _ := newWebhookReceiverFixture(t)
	body := []byte(`{"ref":"refs/heads/main","repository":{"full_name":"acme/app"}}`)
	var responses []string
	for _, signature := range []string{"", signWebhook("wrong", body), signWebhook(webhookTestSecret, body), signWebhook(webhookTestSecret, body)} {
		w := postWebhook(server, "demo", signature, "delivery-secret", "push", body)
		responses = append(responses, w.Body.String()+fmtHeader(w.Header()))
	}
	events, err := st.ListEvents(store.WithWorkspace(t.Context(), "demo"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		responses = append(responses, string(event.Payload))
	}
	output := logs.String() + strings.Join(responses, "\n")
	if !strings.Contains(logs.String(), "delivery=delivery-secret") {
		t.Fatalf("receiver log missing: %s", logs.String())
	}
	if strings.Contains(output, webhookTestSecret) || strings.Contains(output, hex.EncodeToString([]byte(webhookTestSecret))) {
		t.Fatal("webhook secret emitted")
	}
}

func fmtHeader(h http.Header) string {
	var b strings.Builder
	for key, values := range h {
		b.WriteString(key + ":" + strings.Join(values, ",") + "\n")
	}
	return b.String()
}

// receiptSpy replaces the App while the receiver reads the webhook secret, and
// keeps what the receiver then records.
type receiptSpy struct {
	store.Backend
	// replace runs after the secret was read and before it is returned.
	replace            func()
	received, verified time.Time
	accepted           bool
}

func (s *receiptSpy) GetWorkspaceGitHubWebhookSecretForUse(ctx context.Context, id string) (string, time.Time, error) {
	secret, connectedAt, err := s.Backend.GetWorkspaceGitHubWebhookSecretForUse(ctx, id)
	if s.replace != nil {
		s.replace()
	}
	return secret, connectedAt, err
}

func (s *receiptSpy) RecordGitHubWebhookDelivery(ctx context.Context, id, deliveryID, event string, received, verified time.Time) (bool, error) {
	accepted, err := s.Backend.RecordGitHubWebhookDelivery(ctx, id, deliveryID, event, received, verified)
	s.received, s.verified, s.accepted = received, verified, accepted
	return accepted, err
}

// TestWebhookReceiptBeforeSecret: a replacement that lands while the receiver
// reads the secret is later than the receipt. The delivery is recorded and
// applied, but it does not count for the new App.
func TestWebhookReceiptBeforeSecret(t *testing.T) {
	const replacementSecret = "replacement-webhook-secret-material"
	server, st, applier := newWebhookReceiverFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	_, old, err := st.GetWorkspaceGitHubWebhookSecretForUse(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	var connected core.WorkspaceGitHubAppStatus
	spy := &receiptSpy{Backend: st}
	spy.replace = func() {
		app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 8, AppSlug: "conveyor-demo", ClientID: "client"}, PrivateKey: "replacement-app-private-key", WebhookSecret: replacementSecret}
		if connected, err = st.StoreWorkspaceGitHubApp(ctx, "demo", app); err != nil {
			t.Fatal(err)
		}
	}
	server.GitHubWebhooks = spy
	body := []byte(`{"action":"opened"}`)
	if w := postWebhook(server, "demo", signWebhook(webhookTestSecret, body), "during", "pull_request", body); w.Code != http.StatusAccepted {
		t.Fatalf("delivery during the replacement: %d %s", w.Code, w.Body.String())
	}
	if connected.AppID != 8 || !spy.accepted {
		t.Fatalf("replaced by App %d, receipt accepted=%t", connected.AppID, spy.accepted)
	}
	if !spy.received.Before(connected.ConnectedAt) {
		t.Fatalf("received at %s, want earlier than the new connection %s", spy.received, connected.ConnectedAt)
	}
	if !spy.verified.Equal(old) {
		t.Fatalf("verified under the connection %s, want %s", spy.verified, old)
	}
	if applier.count() != 1 || !applier.deliveries[0].ReceivedAt.Equal(spy.received) {
		t.Fatalf("submitted %d deliveries, want one with the recorded receipt", applier.count())
	}
	status, err := st.GitHubWebhookStatus(ctx, "demo")
	if err != nil || status.HasWebhookDelivery() || status.LastDeliveryAt != nil {
		t.Fatalf("status after the replacement=%+v err=%v, want no delivery", status, err)
	}
	spy.replace = nil
	if w := postWebhook(server, "demo", signWebhook(replacementSecret, body), "after", "pull_request", body); w.Code != http.StatusAccepted {
		t.Fatalf("delivery of the new App: %d %s", w.Code, w.Body.String())
	}
	status, err = st.GitHubWebhookStatus(ctx, "demo")
	if err != nil || !status.HasWebhookDelivery() || !status.LastDeliveryAt.Equal(spy.received.Truncate(time.Microsecond)) || !spy.verified.Equal(connected.ConnectedAt) {
		t.Fatalf("status after a delivery of the new App=%+v err=%v, want %s", status, err, spy.received)
	}
}

const (
	webhookBoundaryMarker = "webhook-boundary-body-marker"
	webhookBoundaryCause  = "webhook-boundary-cause"
)

var webhookBoundaryBody = []byte(`{"action":"closed","note":"` + webhookBoundaryMarker + `","pull_request":{"number":1},"repository":{"full_name":"acme/app"}}`)

// webhookBoundaryStore keeps each call that the receiver makes to the webhook
// store, in order, and the actor and the workspace that it recorded under. The
// step named by fail answers with an error instead.
type webhookBoundaryStore struct {
	store.Backend
	fail      string
	trace     []string
	actor     store.Actor
	workspace string
}

// failure is an ordinary store error. It also holds the webhook secret, which
// the App store registered with the log filter.
func (s *webhookBoundaryStore) failure(step string) error {
	s.trace = append(s.trace, step+" failed")
	return errors.New(webhookBoundaryCause + ": connection lost for " + webhookTestSecret)
}

func (s *webhookBoundaryStore) GetWorkspaceGitHubWebhookSecretForUse(ctx context.Context, id string) (string, time.Time, error) {
	if s.fail == "read" {
		return "", time.Time{}, s.failure("read")
	}
	s.trace = append(s.trace, "read")
	return s.Backend.GetWorkspaceGitHubWebhookSecretForUse(ctx, id)
}

func (s *webhookBoundaryStore) RecordGitHubWebhookDelivery(ctx context.Context, id, deliveryID, event string, received, verified time.Time) (bool, error) {
	s.actor = store.ActorFromContext(ctx)
	s.workspace, _ = store.WorkspaceFromContext(ctx)
	if s.fail == "record" {
		return false, s.failure("record")
	}
	accepted, err := s.Backend.RecordGitHubWebhookDelivery(ctx, id, deliveryID, event, received, verified)
	s.trace = append(s.trace, fmt.Sprintf("record %s new=%t", deliveryID, accepted))
	return accepted, err
}

// webhookBoundaryFixture is the mounted receiver with its store calls and its
// log lines, the access line of the router included.
type webhookBoundaryFixture struct {
	t       *testing.T
	server  *Server
	spy     *webhookBoundaryStore
	applier *fakeWebhookApplier
	logs    *bytes.Buffer
}

func newWebhookBoundaryFixture(t *testing.T) *webhookBoundaryFixture {
	t.Helper()
	logs := captureLog(t)
	original := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(log.Writer(), "", 0), NoColor: true})
	t.Cleanup(func() { middleware.DefaultLogger = original })
	server, st, applier := newWebhookReceiverFixture(t)
	spy := &webhookBoundaryStore{Backend: st}
	server.GitHubWebhooks = spy
	return &webhookBoundaryFixture{t: t, server: server, spy: spy, applier: applier, logs: logs}
}

type webhookBoundaryState struct {
	Status    core.GitHubWebhookStatus
	Events    []core.Event
	Submitted int
}

func (f *webhookBoundaryFixture) state() webhookBoundaryState {
	f.t.Helper()
	ctx := store.WithWorkspace(f.t.Context(), "demo")
	status, err := f.spy.GitHubWebhookStatus(ctx, "demo")
	if err != nil {
		f.t.Fatal(err)
	}
	events, err := f.spy.ListEvents(ctx, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return webhookBoundaryState{status, events, f.applier.count()}
}

// requireAnswer checks the status and the one error or status code of a body.
func (f *webhookBoundaryFixture) requireAnswer(w *httptest.ResponseRecorder, status int, field, code string) {
	f.t.Helper()
	var answer map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		f.t.Fatal(err)
	}
	if want := map[string]string{field: code}; w.Code != status || !reflect.DeepEqual(answer, want) {
		f.t.Fatalf("answer %d %v, want %d %v", w.Code, answer, status, want)
	}
}

// requireLines takes the lines of one request. They must be the access line
// and the receiver's own line, which holds every part of want. No line may hold
// the secret, the signature or the body. A failure never prints a line, because
// the line can hold what must stay private.
func (f *webhookBoundaryFixture) requireLines(status int, signature string, want ...string) {
	f.t.Helper()
	logged := f.logs.String()
	f.logs.Reset()
	if access := fmt.Sprintf(" - %d ", status); strings.Count(logged, "/v1/github/webhook/demo HTTP/1.1") != 1 || strings.Count(logged, access) != 1 {
		f.t.Error("the log does not hold one access line with the status")
	}
	receiver := []string{}
	for line := range strings.Lines(logged) {
		if strings.Contains(line, "GitHub webhook: ") {
			receiver = append(receiver, line)
		}
	}
	if len(receiver) != min(len(want), 1) {
		f.t.Errorf("the receiver wrote %d lines, want %d", len(receiver), min(len(want), 1))
	}
	for _, part := range want {
		if len(receiver) == 1 && !strings.Contains(receiver[0], part) {
			f.t.Errorf("the receiver's line does not hold %s", part)
		}
	}
	for name, private := range map[string]string{"secret": webhookTestSecret, "signature": strings.TrimPrefix(signature, "sha256="), "body": webhookBoundaryMarker} {
		if strings.Contains(logged, private) {
			f.t.Errorf("the log holds the %s marker", name)
		}
	}
}

// requireRetry sends the delivery again after its failure. It is accepted and
// submitted once, and a further copy is a duplicate, so the failure kept
// nothing of it.
func (f *webhookBoundaryFixture) requireRetry(delivery string) {
	f.t.Helper()
	f.spy.fail, f.spy.trace = "", nil
	signature := signWebhook(webhookTestSecret, webhookBoundaryBody)
	f.requireAnswer(postWebhook(f.server, "demo", signature, delivery, "pull_request", webhookBoundaryBody), http.StatusAccepted, "status", "accepted")
	f.requireAnswer(postWebhook(f.server, "demo", signature, delivery, "pull_request", webhookBoundaryBody), http.StatusOK, "status", "duplicate")
	want := []string{"read", "record " + delivery + " new=true", "read", "record " + delivery + " new=false"}
	if state := f.state(); !reflect.DeepEqual(f.spy.trace, want) || state.Submitted != 1 || !state.Status.HasWebhookDelivery() {
		f.t.Fatalf("after the retry: trace=%q state=%+v", f.spy.trace, state)
	}
}

// webhookBoundaryReader gives the whole signed body and then fails.
type webhookBoundaryReader struct {
	body  io.Reader
	calls int
}

func (r *webhookBoundaryReader) Read(p []byte) (int, error) {
	r.calls++
	n, err := r.body.Read(p)
	if err == io.EOF {
		err = errors.New("connection reset")
	}
	return n, err
}

// TestWebhookBoundaryRead: a body that cannot be read answers 400, reaches no
// store and submits nothing, although every byte of it arrived and was signed.
func TestWebhookBoundaryRead(t *testing.T) {
	f := newWebhookBoundaryFixture(t)
	before := f.state()
	signature := signWebhook(webhookTestSecret, webhookBoundaryBody)
	reader := &webhookBoundaryReader{body: bytes.NewReader(webhookBoundaryBody)}
	req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook/demo", reader)
	req.Header.Set("X-Hub-Signature-256", signature)
	req.Header.Set("X-GitHub-Delivery", "unreadable")
	req.Header.Set("X-GitHub-Event", "pull_request")
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	f.requireAnswer(w, http.StatusBadRequest, "error", "invalid_body")
	if reader.calls == 0 || len(f.spy.trace) != 0 {
		t.Fatalf("reads of the body=%d, store calls=%q, want no store call", reader.calls, f.spy.trace)
	}
	if after := f.state(); !reflect.DeepEqual(after, before) {
		t.Fatalf("state=%+v, want %+v", after, before)
	}
	f.requireLines(http.StatusBadRequest, signature)
	f.requireRetry("unreadable")
}

// TestWebhookBoundaryStore: a failed read of the secret and a failed record of
// a signed delivery each answer 500, keep nothing and submit nothing. Each
// writes one line with the step and the cause. That line hides the secret,
// which the store's error holds.
func TestWebhookBoundaryStore(t *testing.T) {
	for _, tc := range []struct {
		fail, step string
		trace      []string
	}{
		{"read", "read webhook secret", []string{"read failed"}},
		{"record", "record delivery", []string{"read", "record failed"}},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			f := newWebhookBoundaryFixture(t)
			before := f.state()
			f.spy.fail = tc.fail
			signature := signWebhook(webhookTestSecret, webhookBoundaryBody)
			w := postWebhook(f.server, "demo", signature, "failed", "pull_request", webhookBoundaryBody)
			f.requireAnswer(w, http.StatusInternalServerError, "error", "internal_error")
			if !reflect.DeepEqual(f.spy.trace, tc.trace) {
				t.Fatalf("store calls=%q, want %q", f.spy.trace, tc.trace)
			}
			if after := f.state(); !reflect.DeepEqual(after, before) {
				t.Fatalf("state=%+v, want %+v", after, before)
			}
			f.requireLines(http.StatusInternalServerError, signature, fmt.Sprintf("step=%q", tc.step), webhookBoundaryCause, "[REDACTED:exact]")
			f.requireRetry("failed")
		})
	}
}

// webhookBoundaryMemberships counts every membership call and fails the test
// for one while it is armed.
type webhookBoundaryMemberships struct {
	t     *testing.T
	armed bool
	calls int
}

func (m *webhookBoundaryMemberships) trap(call string) error {
	m.calls++
	if m.armed {
		m.t.Errorf("the receiver called the membership store: %s", call)
	}
	return nil
}

func (m *webhookBoundaryMemberships) AuthorizeDeployment(context.Context, string, core.Capability) (bool, error) {
	return false, m.trap("AuthorizeDeployment")
}

func (m *webhookBoundaryMemberships) AuthorizeInstanceAdministration(context.Context, string) (bool, error) {
	return false, m.trap("AuthorizeInstanceAdministration")
}

func (m *webhookBoundaryMemberships) AuthorizeWorkspace(context.Context, string, string, core.Capability) (bool, error) {
	return false, m.trap("AuthorizeWorkspace")
}

func (m *webhookBoundaryMemberships) AuthorizeWorkspaceUsers(context.Context, []string, string, core.Capability) (map[string]bool, error) {
	return nil, m.trap("AuthorizeWorkspaceUsers")
}

func (m *webhookBoundaryMemberships) AuthorizeWorkspaceCapabilities(context.Context, string, string, []core.Capability) (map[core.Capability]bool, error) {
	return nil, m.trap("AuthorizeWorkspaceCapabilities")
}

func (m *webhookBoundaryMemberships) ListWorkspacesForUser(context.Context, string) ([]core.Workspace, error) {
	return nil, m.trap("ListWorkspacesForUser")
}

func (m *webhookBoundaryMemberships) ListWorkspaceMembers(context.Context, string, string) ([]core.WorkspaceMembership, error) {
	return nil, m.trap("ListWorkspaceMembers")
}

func (m *webhookBoundaryMemberships) ListWorkspaceInvitations(context.Context, string) ([]core.WorkspaceInvitation, error) {
	return nil, m.trap("ListWorkspaceInvitations")
}

func (m *webhookBoundaryMemberships) GrantWorkspaceRole(context.Context, string, string, core.WorkspaceRole) (core.MembershipGrant, error) {
	return core.MembershipGrant{}, m.trap("GrantWorkspaceRole")
}

func (m *webhookBoundaryMemberships) RevokeWorkspaceInvitation(context.Context, string, string) error {
	return m.trap("RevokeWorkspaceInvitation")
}

func (m *webhookBoundaryMemberships) RevokeWorkspaceRole(context.Context, string, string) error {
	return m.trap("RevokeWorkspaceRole")
}

// TestWebhookBoundaryMembership: a signed delivery without an Authorization
// header or a cookie is accepted, and the receiver asks no membership.
func TestWebhookBoundaryMembership(t *testing.T) {
	server, _, applier := newWebhookReceiverFixture(t)
	members := &webhookBoundaryMemberships{t: t}
	server.Memberships = members
	installed, methods := reflect.ValueOf(server.Memberships), reflect.TypeFor[store.MembershipStore]()
	for i := range methods.NumMethod() {
		call := installed.MethodByName(methods.Method(i).Name)
		arguments := make([]reflect.Value, call.Type().NumIn())
		for j := range arguments {
			arguments[j] = reflect.Zero(call.Type().In(j))
		}
		call.Call(arguments)
	}
	if members.calls != methods.NumMethod() {
		t.Fatalf("the installed store counted %d of %d calls", members.calls, methods.NumMethod())
	}
	members.calls, members.armed = 0, true
	w := postWebhook(server, "demo", signWebhook(webhookTestSecret, webhookBoundaryBody), "no-credential", "pull_request", webhookBoundaryBody)
	if w.Code != http.StatusAccepted || applier.count() != 1 || members.calls != 0 {
		t.Fatalf("answer=%d submitted=%d membership calls=%d, want 202, 1 and 0", w.Code, applier.count(), members.calls)
	}
}

// TestWebhookBoundaryComparison reads the source, because a timing test is not
// reliable. The decoded signature may reach its declaration, its size guard and
// one returned hmac.Equal, and every other return is a refusal.
func TestWebhookBoundaryComparison(t *testing.T) {
	const advice = "Compare the decoded signature only with crypto/hmac.Equal here; review this guard if the verifier moves."
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "github_webhook.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	imported := map[string]bool{}
	for _, spec := range file.Imports {
		imported[spec.Path.Value] = spec.Name == nil
	}
	if !imported[`"crypto/hmac"`] || !imported[`"encoding/hex"`] {
		t.Fatalf("crypto/hmac or encoding/hex is not imported under its own name. %s", advice)
	}
	var verifier *ast.FuncDecl
	for _, declaration := range file.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && function.Name.Name == "validGitHubSignature" {
			verifier = function
		}
	}
	if verifier == nil {
		t.Fatalf("validGitHubSignature is not in this file. %s", advice)
	}
	decoded, declared, compared := "", 0, 0
	allowed := map[*ast.Ident]bool{}
	allow := func(node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			if name, ok := n.(*ast.Ident); ok {
				allowed[name] = true
			}
			return true
		})
	}
	ast.Inspect(verifier.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			call, ok := n.Rhs[0].(*ast.CallExpr)
			if name, named := n.Lhs[0].(*ast.Ident); ok && named && n.Tok == token.DEFINE && types.ExprString(call.Fun) == "hex.DecodeString" {
				decoded = name.Name
				declared++
				allowed[name] = true
			}
		case *ast.BinaryExpr:
			if types.ExprString(n) == "len("+decoded+") != sha256.Size" {
				allow(n)
			}
		case *ast.ReturnStmt:
			switch types.ExprString(n.Results[0]) {
			case "hmac.Equal(" + decoded + ", mac.Sum(nil))":
				compared++
				allow(n)
			case "false":
			default:
				t.Errorf("%s: a return is neither a refusal nor the direct hmac.Equal. %s", files.Position(n.Pos()), advice)
			}
		}
		return true
	})
	if declared != 1 || compared != 1 {
		t.Fatalf("found %d decoded signatures and %d direct hmac.Equal returns, want one of each. %s", declared, compared, advice)
	}
	ast.Inspect(verifier.Body, func(n ast.Node) bool {
		if name, ok := n.(*ast.Ident); ok && name.Name == decoded && !allowed[name] {
			t.Errorf("%s: another use of the decoded signature. %s", files.Position(name.Pos()), advice)
		}
		return true
	})
}

// TestWebhookBoundaryRecorder: the delivery is recorded under the
// github-webhook system actor in the workspace of the route.
func TestWebhookBoundaryRecorder(t *testing.T) {
	f := newWebhookBoundaryFixture(t)
	w := postWebhook(f.server, "demo", signWebhook(webhookTestSecret, webhookBoundaryBody), "recorded", "pull_request", webhookBoundaryBody)
	f.requireAnswer(w, http.StatusAccepted, "status", "accepted")
	if want := []string{"read", "record recorded new=true"}; !reflect.DeepEqual(f.spy.trace, want) {
		t.Fatalf("store calls=%q, want %q", f.spy.trace, want)
	}
	if f.spy.actor != store.SystemActor(GitHubWebhookActor) || GitHubWebhookActor != "github-webhook" || f.spy.workspace != "demo" {
		t.Fatalf("recorded by %+v in %q, want the github-webhook system actor in demo", f.spy.actor, f.spy.workspace)
	}
}

// TestWebhookBoundaryPing: a signed ping is recorded and submitted, and no
// handler runs for it. One mapped delivery of each kind then runs its handler,
// so the counters see a call.
func TestWebhookBoundaryPing(t *testing.T) {
	f := newWebhookBoundaryFixture(t)
	// One delivery at a time runs, and Wait ends it before a read of these.
	var ran, submitted []string
	run := func(event string) error {
		ran = append(ran, event)
		return nil
	}
	applier := &github.WebhookApplier{
		Delivered: func(workspace string) { submitted = append(submitted, workspace) },
		Handlers: github.WebhookHandlers{
			PullRequest:      func(context.Context, string, github.PullRequest) error { return run("pull_request") },
			Checks:           func(context.Context, string, string, []string) error { return run("status") },
			Push:             func(context.Context, string, string) error { return run("push") },
			ReadyIssue:       func(context.Context, string, github.Issue) error { return run("issues") },
			DeploymentStatus: func(context.Context, string, github.DeploymentStatus) error { return run("deployment_status") },
		},
	}
	f.server.GitHubWebhookApplier = applier
	post := func(event, body string) {
		t.Helper()
		ran, submitted = nil, nil
		f.requireAnswer(postWebhook(f.server, "demo", signWebhook(webhookTestSecret, []byte(body)), event+"-1", event, []byte(body)), http.StatusAccepted, "status", "accepted")
		applier.Wait()
	}
	post("ping", `{"zen":"Keep it logically awesome.","hook_id":1,"repository":{"full_name":"acme/app"}}`)
	if want := []string{"read", "record ping-1 new=true"}; !reflect.DeepEqual(f.spy.trace, want) || !f.state().Status.HasWebhookDelivery() || !slices.Equal(submitted, []string{"demo"}) {
		t.Fatalf("store calls=%q submitted=%q, want %q and one for demo", f.spy.trace, submitted, want)
	}
	if len(ran) != 0 {
		t.Fatalf("handlers that ran for a ping: %v, want none", ran)
	}
	for event, body := range map[string]string{
		"pull_request":      string(webhookBoundaryBody),
		"status":            `{"sha":"head","branches":[{"name":"main"}],"repository":{"full_name":"acme/app"}}`,
		"push":              `{"ref":"refs/heads/main","repository":{"full_name":"acme/app"}}`,
		"issues":            `{"action":"labeled","label":{"name":"conveyor:ready"},"issue":{"number":7,"state":"open"},"repository":{"full_name":"acme/app"}}`,
		"deployment_status": `{"deployment_status":{"state":"success","environment":"production","created_at":"2026-11-26T09:30:00Z"},"deployment":{"sha":"5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2"},"repository":{"full_name":"acme/app"}}`,
	} {
		if post(event, body); !slices.Equal(ran, []string{event}) {
			t.Fatalf("handlers that ran for %s: %v, want its own once", event, ran)
		}
	}
}

// TestWebhookBoundaryAnswer: the receiver answers 202 while the handler of the
// delivery still runs. The wait has a limit only so that a receiver that waits
// for the handler fails the test instead of hanging it.
func TestWebhookBoundaryAnswer(t *testing.T) {
	server, _, _ := newWebhookReceiverFixture(t)
	entered, release, returned := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
	applier := &github.WebhookApplier{Handlers: github.WebhookHandlers{PullRequest: func(context.Context, string, github.PullRequest) error {
		entered <- struct{}{}
		<-release
		returned <- struct{}{}
		return nil
	}}}
	server.GitHubWebhookApplier = applier
	answers, answered := make(chan *httptest.ResponseRecorder, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer func() {
		unblock()
		<-answered
		applier.Wait()
	}()
	go func() {
		defer close(answered)
		answers <- postWebhook(server, "demo", signWebhook(webhookTestSecret, webhookBoundaryBody), "slow", "pull_request", webhookBoundaryBody)
	}()
	limit := time.After(10 * time.Second)
	for came := range 2 {
		select {
		case <-entered:
		case w := <-answers:
			if w.Code != http.StatusAccepted {
				t.Fatalf("answer=%d, want 202", w.Code)
			}
		case <-limit:
			t.Fatalf("only %d of the handler's entry and the answer came, so the response waits for the handler's release", came)
		}
	}
	if len(returned) != 0 {
		t.Fatal("the handler returned before its release")
	}
	unblock()
	select {
	case <-returned:
	case <-limit:
		t.Fatal("the handler did not return after its release")
	}
}

// TestWebhookBoundaryLogs: no line holds the secret, the signature or the body
// of a delivery, whatever its outcome. The signature is checked before the
// delivery headers, so a delivery that breaks both rules answers 401.
func TestWebhookBoundaryLogs(t *testing.T) {
	f := newWebhookBoundaryFixture(t)
	valid := signWebhook(webhookTestSecret, webhookBoundaryBody)
	marked := "sha256=" + hex.EncodeToString([]byte("webhook-boundary-signature-mark!"))
	for _, tc := range []struct {
		name, signature, delivery, event, fail string
		status                                 int
		field, code                            string
		changes                                bool
		line                                   []string
	}{
		{"accepted", valid, "logged", "pull_request", "", http.StatusAccepted, "status", "accepted", true, []string{"workspace=demo delivery=logged event=pull_request accepted"}},
		{"duplicate", valid, "logged", "pull_request", "", http.StatusOK, "status", "duplicate", false, []string{"workspace=demo delivery=logged event=pull_request duplicate"}},
		{"no delivery ID", valid, "", "pull_request", "", http.StatusBadRequest, "error", "delivery_headers_required", false, nil},
		{"no event", valid, "nameless", "", "", http.StatusBadRequest, "error", "delivery_headers_required", false, nil},
		{"refused signature", marked, "refused", "pull_request", "", http.StatusUnauthorized, "error", "invalid_signature", false, nil},
		{"refused signature and no delivery ID", marked, "", "pull_request", "", http.StatusUnauthorized, "error", "invalid_signature", false, nil},
		{"failed read", valid, "failed", "pull_request", "read", http.StatusInternalServerError, "error", "internal_error", false, []string{`step="read webhook secret"`, webhookBoundaryCause}},
		{"failed record", valid, "failed", "pull_request", "record", http.StatusInternalServerError, "error", "internal_error", false, []string{`step="record delivery"`, webhookBoundaryCause}},
	} {
		ok := t.Run(tc.name, func(t *testing.T) {
			f.t = t
			before := f.state()
			f.spy.fail = tc.fail
			w := postWebhook(f.server, "demo", tc.signature, tc.delivery, tc.event, webhookBoundaryBody)
			f.requireAnswer(w, tc.status, tc.field, tc.code)
			f.requireLines(tc.status, tc.signature, tc.line...)
			after := f.state()
			if tc.changes {
				if !after.Status.HasWebhookDelivery() || after.Submitted != before.Submitted+1 {
					t.Fatalf("state=%+v, want one new receipt and submission after %+v", after, before)
				}
			} else if !reflect.DeepEqual(after, before) {
				t.Fatalf("state=%+v, want %+v", after, before)
			}
		})
		if !ok {
			// The next case must not read the lines of this one.
			f.logs.Reset()
		}
	}
}
