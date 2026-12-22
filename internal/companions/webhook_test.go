package companions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// recordingQueue is an Enqueuer that keeps every job.
type recordingQueue struct {
	mu   sync.Mutex
	jobs []queue.CompanionWebhookDeliveryArgs
	fail error
}

func (q *recordingQueue) enqueue(_ context.Context, _ string, args queue.CompanionWebhookDeliveryArgs) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.fail != nil {
		return q.fail
	}
	q.jobs = append(q.jobs, args)
	return nil
}

func (q *recordingQueue) all() []queue.CompanionWebhookDeliveryArgs {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]queue.CompanionWebhookDeliveryArgs(nil), q.jobs...)
}

func jobOf(t *testing.T, args queue.CompanionWebhookDeliveryArgs, attempt int) queue.Job {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return queue.Job{WorkspaceID: args.WorkspaceID, ID: "job/" + args.DeliveryID, Kind: args.Kind(), Attempt: attempt, MaxAttempts: queue.CompanionWebhookMaxAttempts, Args: encoded}
}

func verifySignature(secret, timestamp string, body []byte, header string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "." + string(body)))
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(header))
}

// received is one request the receiver saw.
type received struct {
	header http.Header
	body   []byte
	path   string
}

type receiver struct {
	server *httptest.Server
	mu     sync.Mutex
	got    []received
	status atomic.Int32
	delay  atomic.Int64
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{}
	r.status.Store(http.StatusNoContent)
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		r.mu.Lock()
		r.got = append(r.got, received{header: request.Header.Clone(), body: body, path: request.URL.Path})
		r.mu.Unlock()
		if delay := time.Duration(r.delay.Load()); delay > 0 {
			time.Sleep(delay)
		}
		status := int(r.status.Load())
		if status >= 300 && status < 400 {
			w.Header().Set("Location", r.server.URL+"/redirected")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("response body that is never kept"))
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *receiver) requests() []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]received(nil), r.got...)
}

// testDeliverer reaches the loopback receiver through the test-only
// override; production code has no path to it.
func testDeliverer(f fixture, r *receiver) *Deliverer {
	d := &Deliverer{Store: f.st, allowAddress: func(netip.Addr) bool { return true }, timeout: 2 * time.Second}
	if r != nil {
		d.tlsConfig = r.server.Client().Transport.(*http.Transport).TLSClientConfig
	}
	return d
}

// TestSignatureBytes pins the signed bytes: the timestamp, one '.', and the
// body, as lowercase hex behind sha256= (component-companions, Public
// surfaces).
func TestSignatureBytes(t *testing.T) {
	body := []byte(`{"event_id":"evt_1"}`)
	got := Signature("fixture-secret", "2026-12-12T10:00:00Z", body)
	if !verifySignature("fixture-secret", "2026-12-12T10:00:00Z", body, got) || got != strings.ToLower(got) || !strings.HasPrefix(got, "sha256=") || len(got) != len("sha256=")+64 {
		t.Fatalf("signature = %q", got)
	}
	if Signature("fixture-secret", "2026-12-12T10:00:01Z", body) == got || Signature("other", "2026-12-12T10:00:00Z", body) == got {
		t.Fatal("the signature does not bind the timestamp and the secret")
	}
	if DeliveryID("evt_1", "cmp_a") != DeliveryID("evt_1", "cmp_a") || DeliveryID("evt_1", "cmp_a") == DeliveryID("evt_1", "cmp_b") {
		t.Fatal("delivery IDs are not stable per event and connection")
	}
}

// TestEmitSignsOnceAndDeliversSavedBytes proves AC-4.1 and AC-4.2: one
// IDs-only event, one job per subscribed connection with a URL, the
// signature computed once at enqueue, the same bytes sent after a secret
// rotation, all four headers, a recorded 2xx summary, and no second job for
// a repeated event ID.
func TestEmitSignsOnceAndDeliversSavedBytes(t *testing.T) {
	f := newFixture(t)
	r := newReceiver(t)
	subscribed := f.create(t, "Subscribed", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}, WebhookURL: r.server.URL + "/hook"})
	f.create(t, "Unsubscribed", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventWorkOrderClaimable}, WebhookURL: r.server.URL + "/other"})
	f.create(t, "No URL", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	q := &recordingQueue{}
	emitter := &Emitter{Store: f.st, Enqueue: q.enqueue}
	input := store.CompanionEventInput{EventID: "gate.resolved:task-1:7", EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-1", ActorType: "human"}}
	if !emitter.Emit(f.opCtx, "alpha", input) {
		t.Fatal("the first emission recorded nothing")
	}
	if emitter.Emit(f.opCtx, "alpha", input) {
		t.Fatal("a repeated event ID recorded a second event")
	}
	jobs := q.all()
	if len(jobs) != 1 || jobs[0].CompanionID != subscribed.ID || jobs[0].EventType != store.CompanionEventGateResolved {
		t.Fatalf("jobs = %+v", jobs)
	}
	job := jobs[0]
	if !verifySignature(subscribed.WebhookSecret, job.Timestamp, job.Body, job.Signature) {
		t.Fatal("the saved signature does not verify with the connection's secret")
	}
	var body map[string]any
	if err := json.Unmarshal(job.Body, &body); err != nil {
		t.Fatal(err)
	}
	for key := range body {
		if !map[string]bool{"event_id": true, "seq": true, "event_type": true, "workspace_id": true, "occurred_at": true, "payload": true}[key] {
			t.Fatalf("the body carries %q", key)
		}
	}
	if strings.Contains(string(job.Body), subscribed.WebhookSecret) || strings.Contains(string(job.Body), subscribed.BearerToken) {
		t.Fatal("the body carries a secret")
	}
	// A rotation after enqueue changes nothing the job sends.
	if _, err := f.st.RotateCompanionWebhookSecret(f.opCtx, "alpha", subscribed.ID); err != nil {
		t.Fatal(err)
	}
	if err := testDeliverer(f, r).Work(t.Context(), jobOf(t, job, 1)); err != nil {
		t.Fatalf("a 2xx delivery failed: %v", err)
	}
	got := r.requests()
	if len(got) != 1 || got[0].path != "/hook" || string(got[0].body) != string(job.Body) {
		t.Fatalf("received = %+v", got)
	}
	header := got[0].header
	if header.Get("Content-Type") != "application/json" || header.Get("X-Conveyor-Delivery") != job.DeliveryID || header.Get("X-Conveyor-Event") != store.CompanionEventGateResolved || header.Get("X-Conveyor-Timestamp") != job.Timestamp {
		t.Fatalf("headers = %v", header)
	}
	if !verifySignature(subscribed.WebhookSecret, header.Get("X-Conveyor-Timestamp"), got[0].body, header.Get("X-Conveyor-Signature-256")) {
		t.Fatal("the sent signature is not the one saved at enqueue")
	}
	if _, err := time.Parse(time.RFC3339, header.Get("X-Conveyor-Timestamp")); err != nil {
		t.Fatalf("timestamp %q is not RFC3339", header.Get("X-Conveyor-Timestamp"))
	}
	connection, err := f.st.GetCompanionConnection(f.opCtx, "alpha", subscribed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if connection.LastDelivery == nil || connection.LastDelivery.HTTPStatus != http.StatusNoContent || connection.LastDelivery.ErrorClass != "" || connection.LastDelivery.DeliveryID != job.DeliveryID {
		t.Fatalf("last delivery = %+v", connection.LastDelivery)
	}
}

// TestDeliveryFailures walks the approved plan's webhook failure table in
// one test: non-2xx, redirect, timeout, network error, blocked address,
// revoked connection, and invalid job data.
func TestDeliveryFailures(t *testing.T) {
	f := newFixture(t)
	r := newReceiver(t)
	connection := f.create(t, "Failures", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventWorkOrderClaimable}, WebhookURL: r.server.URL + "/hook"})
	q := &recordingQueue{}
	emitter := &Emitter{Store: f.st, Enqueue: q.enqueue}
	emitter.Emit(f.opCtx, "alpha", store.CompanionEventInput{EventID: "work_order.claimable:o-1:created", EventType: store.CompanionEventWorkOrderClaimable, Payload: store.CompanionEventPayload{TaskID: "t-1", WorkOrderID: "o-1", Stage: "implement"}})
	jobs := q.all()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d", len(jobs))
	}
	job := jobs[0]
	last := func() store.CompanionDeliveryStatus {
		t.Helper()
		current, err := f.st.GetCompanionConnection(f.opCtx, "alpha", connection.ID)
		if err != nil || current.LastDelivery == nil {
			t.Fatalf("last delivery = %+v err=%v", current.LastDelivery, err)
		}
		return *current.LastDelivery
	}
	for _, c := range []struct {
		name   string
		status int
		delay  time.Duration
		class  string
		retry  bool
	}{
		{"non-2xx", http.StatusBadGateway, 0, ClassHTTPStatus, true},
		{"redirect", http.StatusFound, 0, ClassRedirect, true},
		{"timeout", http.StatusOK, 3 * time.Second, ClassTimeout, true},
	} {
		r.status.Store(int32(c.status))
		r.delay.Store(int64(c.delay))
		before := len(r.requests())
		err := testDeliverer(f, r).Work(t.Context(), jobOf(t, job, 2))
		if (err != nil) != c.retry || (err != nil && strings.Contains(err.Error(), r.server.URL)) {
			t.Fatalf("%s: err=%v", c.name, err)
		}
		got := last()
		if got.ErrorClass != c.class || (c.class != ClassTimeout && got.HTTPStatus != c.status) || (c.class == ClassTimeout && got.HTTPStatus != 0) {
			t.Fatalf("%s: recorded %+v", c.name, got)
		}
		if requests := r.requests(); len(requests) != before+1 || requests[len(requests)-1].path != "/hook" {
			t.Fatalf("%s: requests = %d, a redirect was followed or nothing was sent", c.name, len(requests)-before)
		}
	}
	r.delay.Store(0)

	// A network error: nothing listens on the address any longer.
	closed := httptest.NewTLSServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	stopped := f.create(t, "Stopped", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventWorkOrderClaimable}, WebhookURL: closedURL})
	stoppedJob := job
	stoppedJob.CompanionID, stoppedJob.DeliveryID = stopped.ID, DeliveryID(job.EventID, stopped.ID)
	if err := testDeliverer(f, nil).Work(t.Context(), jobOf(t, stoppedJob, 1)); err == nil || strings.Contains(err.Error(), closedURL) {
		t.Fatalf("a network error err=%v", err)
	}
	if current, _ := f.st.GetCompanionConnection(f.opCtx, "alpha", stopped.ID); current.LastDelivery == nil || current.LastDelivery.ErrorClass != ClassNetwork {
		t.Fatalf("a network error recorded %+v", current.LastDelivery)
	}

	// The production address rule refuses the loopback receiver: nothing is
	// sent and the refusal is terminal.
	before := len(r.requests())
	if err := (&Deliverer{Store: f.st}).Work(t.Context(), jobOf(t, job, 1)); err != nil {
		t.Fatalf("a blocked address retried: %v", err)
	}
	if len(r.requests()) != before || last().ErrorClass != ClassBlockedAddress {
		t.Fatalf("a blocked address sent %d requests, recorded %+v", len(r.requests())-before, last())
	}

	// Invalid job data and a job of another workspace complete unsent.
	foreign := jobOf(t, job, 1)
	foreign.WorkspaceID = "beta"
	for _, invalid := range []queue.Job{{WorkspaceID: "alpha", Kind: job.Kind(), Args: json.RawMessage(`{`)}, foreign} {
		if err := testDeliverer(f, r).Work(t.Context(), invalid); err != nil {
			t.Fatalf("invalid job err=%v", err)
		}
	}
	if len(r.requests()) != before {
		t.Fatal("an invalid job sent a request")
	}

	// A revoked connection drops the queued job without a send.
	if _, err := f.st.RevokeCompanionConnection(f.opCtx, "alpha", connection.ID); err != nil {
		t.Fatal(err)
	}
	if err := testDeliverer(f, r).Work(t.Context(), jobOf(t, job, 3)); err != nil {
		t.Fatalf("a revoked connection retried: %v", err)
	}
	if len(r.requests()) != before || last().ErrorClass != ClassRevoked {
		t.Fatalf("a revoked connection sent %d requests, recorded %+v", len(r.requests())-before, last())
	}
}

// workspaceStore records the workspace each target read runs in and counts
// the delivery status writes.
type workspaceStore struct {
	store.CompanionStore
	bound, named []string
	records      int
}

func (s *workspaceStore) ListCompanionWebhookTargets(ctx context.Context, workspaceID, eventType string) ([]store.CompanionConnection, error) {
	bound, _ := store.WorkspaceFromContext(ctx)
	s.bound, s.named = append(s.bound, bound), append(s.named, workspaceID)
	return s.CompanionStore.ListCompanionWebhookTargets(ctx, workspaceID, eventType)
}

func (s *workspaceStore) RecordCompanionWebhookDelivery(ctx context.Context, workspaceID, companionID string, status store.CompanionDeliveryStatus) error {
	s.records++
	return s.CompanionStore.RecordCompanionWebhookDelivery(ctx, workspaceID, companionID, status)
}

// TestDeliveryWorksInTheEnvelopeWorkspace proves the queue's workspace rule
// for a webhook job (component-durable-queue, How it works, step 1). A job
// whose data names another workspace completes with one line that names both,
// and with no target read, status write, or request. A matching job reads its
// target in the envelope's workspace and is delivered.
func TestDeliveryWorksInTheEnvelopeWorkspace(t *testing.T) {
	f := newFixture(t)
	r := newReceiver(t)
	f.create(t, "Workspace", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}, WebhookURL: r.server.URL})
	q := &recordingQueue{}
	(&Emitter{Store: f.st, Enqueue: q.enqueue}).Emit(f.opCtx, "alpha", store.CompanionEventInput{EventID: "gate.resolved:task-w:1", EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-w"}})
	jobs := q.all()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d", len(jobs))
	}
	matching := jobOf(t, jobs[0], 1)
	heldByAnother := matching
	heldByAnother.WorkspaceID = "beta"
	foreignArgs := jobs[0]
	foreignArgs.WorkspaceID = "beta"
	namesAnother := jobOf(t, foreignArgs, 1)
	namesAnother.WorkspaceID = "alpha"
	// The context arrives bound to a workspace that neither name uses.
	ambient := store.WithWorkspace(t.Context(), "ambient")
	for _, c := range []struct {
		name, line string
		job        queue.Job
	}{
		{"held by another", ` workspace="beta" args_workspace="alpha"`, heldByAnother},
		{"names another", ` workspace="alpha" args_workspace="beta"`, namesAnother},
	} {
		observed := &workspaceStore{CompanionStore: f.st}
		var lines []string
		d := testDeliverer(f, r)
		d.Store, d.Logf = observed, func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
		if err := d.Work(ambient, c.job); err != nil {
			t.Errorf("%s: err=%v, want the job complete", c.name, err)
		}
		if len(lines) != 1 || !strings.Contains(lines[0], c.line) {
			t.Errorf("%s: log lines=%q, want one that names both workspaces", c.name, lines)
		}
		if len(observed.bound) != 0 || observed.records != 0 || len(r.requests()) != 0 {
			t.Errorf("%s: target reads=%d status writes=%d requests=%d, want none", c.name, len(observed.bound), observed.records, len(r.requests()))
		}
	}
	if t.Failed() {
		return
	}
	observed := &workspaceStore{CompanionStore: f.st}
	d := testDeliverer(f, r)
	d.Store = observed
	if err := d.Work(ambient, matching); err != nil {
		t.Fatalf("a matching job failed: %v", err)
	}
	if !slices.Equal(observed.bound, []string{"alpha"}) || !slices.Equal(observed.named, []string{"alpha"}) {
		t.Fatalf("target reads bound to %q and named %q, want one in the envelope's workspace", observed.bound, observed.named)
	}
	if len(r.requests()) != 1 || observed.records != 1 {
		t.Fatalf("requests=%d status writes=%d, want one of each", len(r.requests()), observed.records)
	}
}

// TestPublicAddressTable pins the SSRF rule for IPv4, IPv6, and mapped
// forms (component-companions invariant 8).
func TestPublicAddressTable(t *testing.T) {
	for address, public := range map[string]bool{
		"93.184.216.34": true, "2606:2800:220:1:248:1893:25c8:1946": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.64.0.1": false, "0.0.0.0": false, "255.255.255.255": false, "224.0.0.1": false, "198.18.0.1": false,
		"::1": false, "::": false, "fe80::1": false, "fc00::1": false, "ff02::1": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "64:ff9b::a00:1": false,
	} {
		if got := PublicAddress(netip.MustParseAddr(address)); got != public {
			t.Fatalf("PublicAddress(%s) = %v, want %v", address, got, public)
		}
	}
	// A literal address in the URL is refused before any dial, and a
	// non-HTTPS URL is refused outright.
	d := &Deliverer{}
	if _, class := d.send(t.Context(), "https://127.0.0.1:1/x", queue.CompanionWebhookDeliveryArgs{Body: []byte("{}")}); class != ClassBlockedAddress {
		t.Fatalf("a loopback literal class = %q", class)
	}
	if _, class := d.send(t.Context(), "http://example.test/x", queue.CompanionWebhookDeliveryArgs{Body: []byte("{}")}); class != ClassBlockedURL {
		t.Fatalf("an http URL class = %q", class)
	}
	// A host name that resolves to loopback is refused at dial time.
	if _, class := d.send(t.Context(), "https://localhost:1/x", queue.CompanionWebhookDeliveryArgs{Body: []byte("{}")}); class != ClassBlockedAddress {
		t.Fatalf("a name that resolves to loopback class = %q", class)
	}
}

// countingStore counts every Companion store call.
type countingStore struct {
	store.CompanionStore
	calls atomic.Int64
}

func (c *countingStore) ListCompanionWebhookTargets(ctx context.Context, workspaceID, eventType string) ([]store.CompanionConnection, error) {
	c.calls.Add(1)
	return c.CompanionStore.ListCompanionWebhookTargets(ctx, workspaceID, eventType)
}

func (c *countingStore) ListCompanionEvents(ctx context.Context, workspaceID, companionID, after string, limit int) (store.CompanionEventPage, error) {
	c.calls.Add(1)
	return c.CompanionStore.ListCompanionEvents(ctx, workspaceID, companionID, after, limit)
}

func (c *countingStore) AppendCompanionEvent(ctx context.Context, workspaceID string, event store.CompanionEventInput) (store.CompanionEvent, error) {
	c.calls.Add(1)
	return c.CompanionStore.AppendCompanionEvent(ctx, workspaceID, event)
}

// TestIdleRuntimeRunsNoQuery proves AC-4.4 for the Companion runtime: the
// emitter, hooks, and deliverer start no timer and run no statement while
// no job or write exists.
func TestIdleRuntimeRunsNoQuery(t *testing.T) {
	f := newFixture(t)
	counting := &countingStore{CompanionStore: f.st}
	emitter := &Emitter{Store: counting, Enqueue: (&recordingQueue{}).enqueue}
	_ = &Hooks{Emitter: emitter, Store: f.st}
	_ = &Deliverer{Store: counting}
	time.Sleep(100 * time.Millisecond)
	if calls := counting.calls.Load(); calls != 0 {
		t.Fatalf("an idle Companion runtime ran %d store calls", calls)
	}
}

// TestDeliveryTargetReadFailureRetries injects a backend error into the
// deliverer's read of the current targets: the job fails for a retry, nothing
// is sent, and no delivery status is recorded.
func TestDeliveryTargetReadFailureRetries(t *testing.T) {
	f := newFixture(t)
	r := newReceiver(t)
	connection := f.create(t, "Target read", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}, WebhookURL: r.server.URL})
	q := &recordingQueue{}
	(&Emitter{Store: f.st, Enqueue: q.enqueue}).Emit(f.opCtx, "alpha", store.CompanionEventInput{EventID: "gate.resolved:task-r:1", EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-r"}})
	jobs := q.all()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d", len(jobs))
	}
	d := testDeliverer(f, r)
	d.Store = &failingStore{CompanionStore: f.st, fail: "targets"}
	if err := d.Work(t.Context(), jobOf(t, jobs[0], 1)); err == nil {
		t.Fatal("a failed target read completed the job")
	}
	if len(r.requests()) != 0 {
		t.Fatal("a failed target read sent a request")
	}
	if current, err := f.st.GetCompanionConnection(f.opCtx, "alpha", connection.ID); err != nil || current.LastDelivery != nil {
		t.Fatalf("a failed target read recorded %+v err=%v", current.LastDelivery, err)
	}
}
