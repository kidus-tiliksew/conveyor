package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// waitRunner waits for all admitted jobs on r to finish and release their
// slots, bounded by a test deadline so a stuck worker fails instead of hanging.
func waitRunner(t *testing.T, r *feedbackNotificationRunner) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		r.wait()
		close(done)
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatal("timed out waiting for feedback notification workers to finish")
	}
}

// waitFeedbackNotifications waits for all admitted off-request feedback
// notification jobs on s to finish and release their slots, bounded by a test
// deadline so a stuck worker fails the test instead of hanging.
func waitFeedbackNotifications(t *testing.T, s *Server) {
	t.Helper()
	waitRunner(t, s.feedbackNotifier())
}

func waitRecorder(t *testing.T, ch <-chan *httptest.ResponseRecorder, limit time.Duration, label string) *httptest.ResponseRecorder {
	t.Helper()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case rec := <-ch:
		return rec
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
		return nil
	}
}

func drainRecorder(ch <-chan *httptest.ResponseRecorder, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	}
}

// blockingFeedbackNotificationStore blocks the first blockLimit notification
// reads (ReadFeedbackReports or CrateNames) until release is closed or ctx
// ends (unless ignoreCancel is true).
type blockingFeedbackNotificationStore struct {
	store.Backend
	blockLimit   int32
	ignoreCancel bool
	entered      chan struct{}
	enteredCh    chan struct{}
	ctxDoneCh    chan struct{}
	release      <-chan struct{}
	once         sync.Once
	blocked      atomic.Int32
	totalReads   atomic.Int32
}

func newBlockingFeedbackNotificationStore(backend store.Backend) (*blockingFeedbackNotificationStore, chan struct{}) {
	return newBlockingFeedbackNotificationStoreN(backend, 1, false)
}

func newBlockingFeedbackNotificationStoreN(backend store.Backend, limit int32, ignoreCancel bool) (*blockingFeedbackNotificationStore, chan struct{}) {
	release := make(chan struct{})
	buf := max(int(limit), 1) + 16
	return &blockingFeedbackNotificationStore{
		Backend:      backend,
		blockLimit:   limit,
		ignoreCancel: ignoreCancel,
		entered:      make(chan struct{}),
		enteredCh:    make(chan struct{}, buf),
		ctxDoneCh:    make(chan struct{}, buf),
		release:      release,
	}, release
}

func (s *blockingFeedbackNotificationStore) blockIfNeeded(ctx context.Context) error {
	s.totalReads.Add(1)
	if s.blocked.Add(1) > s.blockLimit {
		return nil
	}
	s.once.Do(func() { close(s.entered) })
	s.enteredCh <- struct{}{}
	if s.ignoreCancel {
		select {
		case <-ctx.Done():
			s.ctxDoneCh <- struct{}{}
		case <-s.release:
			return nil
		}
		<-s.release
		return nil
	}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *blockingFeedbackNotificationStore) ReadFeedbackReports(ctx context.Context, ids []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	if err := s.blockIfNeeded(ctx); err != nil {
		return nil, store.FeedbackReportDetails{}, err
	}
	return s.Backend.ReadFeedbackReports(ctx, ids)
}

func (s *blockingFeedbackNotificationStore) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	if err := s.blockIfNeeded(ctx); err != nil {
		return nil, err
	}
	return s.Backend.CrateNames(ctx, ids)
}

func waitSignal(t *testing.T, ch <-chan struct{}, limit time.Duration, label string) {
	t.Helper()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitCount(t *testing.T, ch <-chan struct{}, n int, limit time.Duration, label string) {
	t.Helper()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for i := range n {
		select {
		case <-ch:
		case <-timer.C:
			t.Fatalf("timed out waiting for %s (%d/%d reached)", label, i, n)
		}
	}
}

func releaseOnce(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// TestFeedbackReportReservationSettledWhileNotificationReadBlocked proves that
// once RecordFeedbackReports commits, the key's rate reservation is settled
// before notification reads finish: an outside-window request (>= 5s) returns
// 202 and persists without waiting for release, and an inside-window request
// (< 5s) returns 429 with Retry-After in 1..5 without waiting for release
// (component-production-feedback v9 invariant 27; component-feedback-reports
// v12 invariant 10).
func TestFeedbackReportReservationSettledWhileNotificationReadBlocked(t *testing.T) {
	t.Parallel()
	const waitLimit = time.Second

	t.Run("outside window answers 202 without waiting", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		notifier, _ := hookNotifier(h.st)
		blocked, release := newBlockingFeedbackNotificationStore(h.st)
		unlock := releaseOnce(release)
		defer func() {
			unlock()
			waitFeedbackNotifications(t, h.server)
		}()
		h.server.Store = blocked
		h.server.Notifier = notifier
		h.advance(feedbackSignalWindow)

		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			firstDone <- h.sendReport(h.key.Value, reportBody(reportEntryJSON("first-blocked")))
		}()
		waitSignal(t, blocked.entered, waitLimit, "first notification read entry")

		h.advance(feedbackSignalWindow)
		secondDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, environmentReportPath, strings.NewReader(reportBody(reportEntryJSON("second-outside"))))
			req.Header.Set("Authorization", "Bearer "+h.key.Value)
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			secondDone <- rec
		}()

		timer := time.NewTimer(waitLimit)
		defer timer.Stop()
		var second *httptest.ResponseRecorder
		select {
		case second = <-secondDone:
		case <-timer.C:
			unlock()
			drainRecorder(firstDone, waitLimit)
			t.Fatal("outside-window report request waited for blocked notification read")
		}
		if second.Code != http.StatusAccepted {
			unlock()
			drainRecorder(firstDone, waitLimit)
			t.Fatalf("second status=%d body=%s, want 202", second.Code, second.Body)
		}
		if got := h.reportByKey("second-outside"); got.Key != "second-outside" {
			t.Fatalf("second report not stored: %+v", got)
		}

		unlock()
		first := waitRecorder(t, firstDone, waitLimit, "first outside-window report response")
		if first.Code != http.StatusAccepted {
			t.Fatalf("first status=%d body=%s, want 202", first.Code, first.Body)
		}
		waitFeedbackNotifications(t, h.server)
	})

	t.Run("inside window answers 429 without waiting", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		notifier, _ := hookNotifier(h.st)
		blocked, release := newBlockingFeedbackNotificationStore(h.st)
		unlock := releaseOnce(release)
		defer func() {
			unlock()
			waitFeedbackNotifications(t, h.server)
		}()
		h.server.Store = blocked
		h.server.Notifier = notifier
		h.advance(feedbackSignalWindow)

		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			firstDone <- h.sendReport(h.key.Value, reportBody(reportEntryJSON("first-inside")))
		}()
		waitSignal(t, blocked.entered, waitLimit, "first notification read entry")

		h.advance(2 * time.Second)
		secondDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, environmentReportPath, strings.NewReader(reportBody(reportEntryJSON("second-inside"))))
			req.Header.Set("Authorization", "Bearer "+h.key.Value)
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			secondDone <- rec
		}()

		timer := time.NewTimer(waitLimit)
		defer timer.Stop()
		var second *httptest.ResponseRecorder
		select {
		case second = <-secondDone:
		case <-timer.C:
			unlock()
			drainRecorder(firstDone, waitLimit)
			t.Fatal("inside-window report request waited for blocked notification read")
		}
		retryAfter, err := strconv.Atoi(second.Header().Get("Retry-After"))
		if second.Code != http.StatusTooManyRequests || err != nil || retryAfter < 1 || retryAfter > 5 {
			unlock()
			drainRecorder(firstDone, waitLimit)
			t.Fatalf("second status=%d Retry-After=%q body=%s, want 429 with Retry-After 1..5", second.Code, second.Header().Get("Retry-After"), second.Body)
		}

		unlock()
		first := waitRecorder(t, firstDone, waitLimit, "first inside-window report response")
		if first.Code != http.StatusAccepted {
			t.Fatalf("first status=%d body=%s, want 202", first.Code, first.Body)
		}
		waitFeedbackNotifications(t, h.server)
	})
}

// TestFeedbackReportRouteCompletesBodyBeforeNotificationRead serves the real
// report route through httptest.NewServer with the first notification read
// blocked and proves both read entry and full client EOF occur before release,
// with exact JSON bytes, and that mail is enqueued after release.
func TestFeedbackReportRouteCompletesBodyBeforeNotificationRead(t *testing.T) {
	t.Parallel()
	const waitLimit = time.Second

	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
	blocked, release := newBlockingFeedbackNotificationStore(h.st)
	unlock := releaseOnce(release)
	h.server.Store = blocked
	h.server.Notifier = notifier
	h.advance(feedbackSignalWindow)
	arrived := store.EnvironmentTime(h.clock())
	wantBody, err := json.Marshal(map[string]time.Time{"accepted_at": arrived})
	if err != nil {
		t.Fatal(err)
	}
	wantBody = append(wantBody, '\n')

	ts := httptest.NewServer(h.handler)
	defer func() {
		unlock()
		waitFeedbackNotifications(t, h.server)
		ts.Close()
	}()

	type clientResult struct {
		status      int
		contentType string
		body        []byte
		err         error
	}
	done := make(chan clientResult, 1)
	go func() {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+environmentReportPath, strings.NewReader(reportBody(reportEntryJSON("eof-report"))))
		if reqErr != nil {
			done <- clientResult{err: reqErr}
			return
		}
		req.Header.Set("Authorization", "Bearer "+h.key.Value)
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: waitLimit}
		resp, doErr := client.Do(req)
		if doErr != nil {
			done <- clientResult{err: doErr}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		done <- clientResult{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: body, err: readErr}
	}()

	waitSignal(t, blocked.entered, waitLimit, "report notification read entry")
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()
	var res clientResult
	select {
	case res = <-done:
	case <-timer.C:
		unlock()
		t.Fatal("report client did not receive complete response body before notification read release")
	}
	if res.err != nil {
		t.Fatalf("report client error before release: %v", res.err)
	}
	if res.status != http.StatusAccepted || !strings.HasPrefix(res.contentType, "application/json") || string(res.body) != string(wantBody) {
		t.Fatalf("status=%d content-type=%q body=%q, want 202 application/json %q", res.status, res.contentType, string(res.body), string(wantBody))
	}

	unlock()
	waitFeedbackNotifications(t, h.server)
	if emails := recorder.emails(); len(emails) != 1 {
		t.Fatalf("emails after release = %d, want 1", len(emails))
	}
	if got := entriesWith(pendingDigestEntries(t, h.st, h.ctx), ":feedback_report:"); got == 0 {
		t.Fatal("expected feedback digest entries after release")
	}
}

// TestReplyMessageRouteCompletesBodyBeforeNotificationRead serves the real
// reply message route through httptest.NewServer with the first crate-name
// notification read blocked and proves both read entry and full client EOF
// occur before release, with exact JSON bytes, and that mail is enqueued after
// release.
func TestReplyMessageRouteCompletesBodyBeforeNotificationRead(t *testing.T) {
	t.Parallel()
	const waitLimit = time.Second

	h := newReplyPublicHarness(t, 0, roomy)
	notifier, recorder := hookNotifier(h.st)
	feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
	blocked, release := newBlockingFeedbackNotificationStore(h.double)
	unlock := releaseOnce(release)
	h.server.Store = blocked
	h.server.Notifier = notifier

	ts := httptest.NewServer(h.handler)
	defer func() {
		unlock()
		waitFeedbackNotifications(t, h.server)
		ts.Close()
	}()

	type clientResult struct {
		status      int
		contentType string
		body        []byte
		err         error
	}
	done := make(chan clientResult, 1)
	go func() {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/v1/reply/messages", strings.NewReader(replyMessageBody(h.link.Value, store.ReplyMessageProblem, "The export button does nothing.")))
		if reqErr != nil {
			done <- clientResult{err: reqErr}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: waitLimit}
		resp, doErr := client.Do(req)
		if doErr != nil {
			done <- clientResult{err: doErr}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		done <- clientResult{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: body, err: readErr}
	}()

	waitSignal(t, blocked.entered, waitLimit, "reply notification crate read entry")
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()
	var res clientResult
	select {
	case res = <-done:
	case <-timer.C:
		unlock()
		t.Fatal("reply client did not receive complete response body before notification read release")
	}
	if res.err != nil {
		t.Fatalf("reply client error before release: %v", res.err)
	}
	if res.status != http.StatusAccepted || !strings.HasPrefix(res.contentType, "application/json") || string(res.body) != "{}\n" {
		t.Fatalf("status=%d content-type=%q body=%q, want 202 application/json %q", res.status, res.contentType, string(res.body), "{}\n")
	}

	unlock()
	waitFeedbackNotifications(t, h.server)
	if emails := recorder.emails(); len(emails) != 1 {
		t.Fatalf("emails after release = %d, want 1", len(emails))
	}
	if got := entriesWith(pendingDigestEntries(t, h.st, h.ctx), ":feedback_report:"); got == 0 {
		t.Fatal("expected reply feedback digest entries after release")
	}
}

// TestFeedbackNotificationsDisabledMailStartsNoJob proves that with mail
// disabled neither the report route nor the reply route starts a background
// notification job or makes a notification read
// (component-operator-notifications v6 invariant 11).
func TestFeedbackNotificationsDisabledMailStartsNoJob(t *testing.T) {
	t.Parallel()

	t.Run("report route", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		notifier, recorder := hookNotifier(h.st)
		notifier.MailEnabled = false
		counter := &hookReadCounter{Backend: h.st}
		h.server.Store = counter
		h.server.Notifier = notifier

		h.acceptReport(reportBody(reportEntryJSON("disabled-report")))
		waitFeedbackNotifications(t, h.server)
		if got := h.server.feedbackNotifier().startedCount(); got != 0 {
			t.Fatalf("started notification jobs = %d, want 0", got)
		}
		if recorder.count() != 0 {
			t.Fatalf("enqueued jobs = %d, want 0", recorder.count())
		}
		if batch, _, one, names := counter.reads(); batch != 0 || one != 0 || names != 0 {
			t.Fatalf("reads batch=%d one=%d names=%d, want all 0", batch, one, names)
		}
	})

	t.Run("reply route", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, roomy)
		notifier, recorder := hookNotifier(h.st)
		notifier.MailEnabled = false
		counter := &hookReadCounter{Backend: h.double}
		h.server.Store = counter
		h.server.Notifier = notifier

		requireReplyStatus(t, "disabled reply", h.send(h.link.Value, "", "Disabled mail message."), http.StatusAccepted)
		waitFeedbackNotifications(t, h.server)
		if got := h.server.feedbackNotifier().startedCount(); got != 0 {
			t.Fatalf("started notification jobs = %d, want 0", got)
		}
		if recorder.count() != 0 {
			t.Fatalf("enqueued jobs = %d, want 0", recorder.count())
		}
		if batch, _, one, names := counter.reads(); batch != 0 || one != 0 || names != 0 {
			t.Fatalf("reads batch=%d one=%d names=%d, want all 0", batch, one, names)
		}
	})
}

// TestFeedbackNotificationsSaturationAndSlotReuse fills all eight shared
// notification slots, proves both report and reply overflows return 202
// normally, persist their records, start no extra work, and emit one
// plain-English IDs-only log line each, and verifies all slots are reusable
// once the blocked jobs finish.
func TestFeedbackNotificationsSaturationAndSlotReuse(t *testing.T) {
	t.Parallel()
	const waitLimit = 2 * time.Second

	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	logs := &hookLog{}
	notifier.Logf = logs.logf
	feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))

	// Enable public reply routes and create a reply link on the same server so
	// both routes share the same eight notification slots.
	h.server.InvitationDelivery.PublicURL = oauthTestIssuer
	h.handler = h.server.Handler()
	crateResp := h.want(http.StatusCreated, http.MethodPost, "/v1/crates", `{"name":"SharedReplies","description":"Shared slot crate"}`)
	var crateBody struct {
		ID string `json:"id"`
	}
	decodeEnvironmentBody(t, crateResp, &crateBody)
	linkBody, _ := createReplyLinkAs(t, h.environmentHarness, crateBody.ID)

	blocked, release := newBlockingFeedbackNotificationStoreN(h.st, feedbackNotificationSlots, false)
	unlock := releaseOnce(release)
	defer func() {
		unlock()
		waitFeedbackNotifications(t, h.server)
	}()
	h.server.Store = blocked
	h.server.Notifier = notifier

	// Fill all eight shared slots (4 reports + 4 replies).
	for i := range 4 {
		h.acceptReport(reportBody(reportEntryJSON(fmt.Sprintf("slot-report-%d", i))))
	}
	for i := range 4 {
		req := httptest.NewRequest(http.MethodPost, "/v1/reply/messages", strings.NewReader(replyMessageBody(linkBody.Value, store.ReplyMessageProblem, fmt.Sprintf("Slot reply %d", i))))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:4321", i+1)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("slot reply %d status=%d body=%s, want 202", i, rec.Code, rec.Body)
		}
	}
	waitCount(t, blocked.enteredCh, feedbackNotificationSlots, waitLimit, "all eight notification slots blocked")
	if got := h.server.feedbackNotifier().startedCount(); got != feedbackNotificationSlots {
		t.Fatalf("started jobs = %d, want %d", got, feedbackNotificationSlots)
	}

	// Overflow report request returns 202, persists, starts no job, logs IDs only.
	overflowReportText := "Sensitive report summary with " + hookSecret
	h.acceptReport(reportBody(`"kind":"error","key":"overflow-report","summary":` + strconv.Quote(overflowReportText)))
	overflowReport := h.reportByKey("overflow-report")

	// Overflow reply request returns 202, persists, starts no job, logs IDs only.
	overflowReplyText := "Sensitive reply text with " + hookSecret
	replyReq := httptest.NewRequest(http.MethodPost, "/v1/reply/messages", strings.NewReader(replyMessageBody(linkBody.Value, store.ReplyMessageRequest, overflowReplyText)))
	replyReq.Header.Set("Content-Type", "application/json")
	replyReq.RemoteAddr = "198.51.100.99:4321"
	replyRec := httptest.NewRecorder()
	h.handler.ServeHTTP(replyRec, replyReq)
	if replyRec.Code != http.StatusAccepted || replyRec.Body.String() != "{}\n" {
		t.Fatalf("overflow reply status=%d body=%q, want 202 %q", replyRec.Code, replyRec.Body.String(), "{}\n")
	}

	if got := h.server.feedbackNotifier().startedCount(); got != feedbackNotificationSlots {
		t.Fatalf("started jobs after overflow = %d, want %d", got, feedbackNotificationSlots)
	}
	if reads := blocked.totalReads.Load(); reads != feedbackNotificationSlots {
		t.Fatalf("notification reads during saturation = %d, want %d", reads, feedbackNotificationSlots)
	}
	allLogs := logs.all()
	if len(allLogs) != 2 {
		t.Fatalf("saturation logs = %q, want 2 lines", allLogs)
	}
	wantReportLog := "Conveyor skipped feedback report notifications because all notification slots are busy. workspace=alpha environment_id=" + h.environment.ID + " report_id=" + overflowReport.ID
	if allLogs[0] != wantReportLog {
		t.Fatalf("report overflow log = %q, want %q", allLogs[0], wantReportLog)
	}
	if !strings.HasPrefix(allLogs[1], "Conveyor skipped reply message notifications because all notification slots are busy. workspace=alpha crate_id="+crateBody.ID+" report_id=rpt-") {
		t.Fatalf("reply overflow log = %q", allLogs[1])
	}
	requireNoText(t, "saturation log", allLogs, hookSecret, overflowReportText, overflowReplyText, linkBody.Value, "SharedReplies", "Production")

	// Release all eight slots and verify completion and slot reuse.
	unlock()
	waitFeedbackNotifications(t, h.server)
	if emails := recorder.emails(); len(emails) != feedbackNotificationSlots {
		t.Fatalf("emails from admitted 8 jobs = %d, want %d", len(emails), feedbackNotificationSlots)
	}

	h.acceptReport(reportBody(reportEntryJSON("after-reuse")))
	waitFeedbackNotifications(t, h.server)
	if got := h.server.feedbackNotifier().startedCount(); got != feedbackNotificationSlots+1 {
		t.Fatalf("started jobs after reuse = %d, want %d", got, feedbackNotificationSlots+1)
	}
	if emails := recorder.emails(); len(emails) != feedbackNotificationSlots+1 {
		t.Fatalf("emails after slot reuse = %d, want %d", len(emails), feedbackNotificationSlots+1)
	}
}

type panicFeedbackStore struct {
	store.Backend
	panicVal string
}

func (s *panicFeedbackStore) ReadFeedbackReports(context.Context, []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	panic(s.panicVal)
}

// TestFeedbackNotificationsSlotReuseAfterTimeoutAndPanic proves that:
//  1. A notification job that hits its deadline stops cleanly with a safe
//     IDs-only log and frees its slot for reuse.
//  2. A slow driver that ignores context cancellation retains its slot until
//     it actually exits (no unbounded replacement), then frees the slot.
//  3. Panics inside the router and inside the runner wrapper are contained
//     with safe IDs-only logs (never logging the panic value) and free their
//     slots for reuse.
func TestFeedbackNotificationsSlotReuseAfterTimeoutAndPanic(t *testing.T) {
	t.Parallel()
	// waitLimit only bounds waits for signals that must arrive, so a loaded CI
	// runner gets headroom while every slot assertion stays exact.
	const waitLimit = 10 * time.Second

	t.Run("timeout frees slot and logs IDs only", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		h.server.feedbackNotificationTimeout = 40 * time.Millisecond
		notifier, recorder := hookNotifier(h.st)
		logs := &hookLog{}
		notifier.Logf = logs.logf
		feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
		blocked, release := newBlockingFeedbackNotificationStore(h.st)
		unlock := releaseOnce(release)
		defer unlock()
		h.server.Store = blocked
		h.server.Notifier = notifier

		secretSummary := "Timeout summary with " + hookSecret
		h.acceptReport(reportBody(`"kind":"error","key":"timeout-report","summary":` + strconv.Quote(secretSummary)))
		waitSignal(t, blocked.entered, waitLimit, "timed-out notification read entry")
		waitFeedbackNotifications(t, h.server)

		if emails := recorder.emails(); len(emails) != 0 {
			t.Fatalf("emails after timeout = %d, want 0", len(emails))
		}
		report := h.reportByKey("timeout-report")
		wantLog := "Conveyor stopped feedback report notifications because the time limit passed. workspace=alpha environment_id=" + h.environment.ID + " report_id=" + report.ID
		if got := logs.all(); len(got) != 1 || got[0] != wantLog {
			t.Fatalf("timeout logs = %q, want [%q]", got, wantLog)
		}
		requireNoText(t, "timeout log", logs.all(), hookSecret, secretSummary, "Production", "deadline")

		// Slot is reused after timeout.
		h.server.Store = h.st
		h.acceptReport(reportBody(reportEntryJSON("after-timeout")))
		waitFeedbackNotifications(t, h.server)
		if emails := recorder.emails(); len(emails) != 1 {
			t.Fatalf("emails after timeout slot reuse = %d, want 1", len(emails))
		}
	})

	t.Run("driver ignoring cancellation retains slot until exit", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		h.server.feedbackNotificationTimeout = 30 * time.Millisecond
		notifier, _ := hookNotifier(h.st)
		logs := &hookLog{}
		notifier.Logf = logs.logf
		blocked, release := newBlockingFeedbackNotificationStoreN(h.st, feedbackNotificationSlots, true)
		unlock := releaseOnce(release)
		defer func() {
			unlock()
			waitFeedbackNotifications(t, h.server)
		}()
		h.server.Store = blocked
		h.server.Notifier = notifier

		for i := range feedbackNotificationSlots {
			h.acceptReport(reportBody(reportEntryJSON(fmt.Sprintf("stuck-driver-%d", i))))
		}
		waitCount(t, blocked.enteredCh, feedbackNotificationSlots, waitLimit, "eight non-cancelling drivers entered")

		// Wait until every job's deadline has actually expired: because the
		// drivers ignore ctx.Done() and stay blocked on release, all eight
		// slots remain occupied and a ninth request skips cleanly.
		waitCount(t, blocked.ctxDoneCh, feedbackNotificationSlots, waitLimit, "eight job deadlines expired")
		h.acceptReport(reportBody(reportEntryJSON("overflow-while-stuck")))
		if got := h.server.feedbackNotifier().startedCount(); got != feedbackNotificationSlots {
			t.Fatalf("started jobs while drivers ignore cancellation = %d, want %d", got, feedbackNotificationSlots)
		}

		unlock()
		waitFeedbackNotifications(t, h.server)

		// Once the stuck drivers exit, slots are freed and reusable.
		h.server.Store = h.st
		h.acceptReport(reportBody(reportEntryJSON("after-stuck-exit")))
		waitFeedbackNotifications(t, h.server)
		if got := h.server.feedbackNotifier().startedCount(); got != feedbackNotificationSlots+1 {
			t.Fatalf("started jobs after stuck drivers exited = %d, want %d", got, feedbackNotificationSlots+1)
		}
	})

	t.Run("panic in router and runner frees slot and never logs panic value", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		notifier, recorder := hookNotifier(h.st)
		logs := &hookLog{}
		notifier.Logf = logs.logf
		feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
		panicSecret := "panic secret " + hookSecret
		h.server.Store = &panicFeedbackStore{Backend: h.st, panicVal: panicSecret}
		h.server.Notifier = notifier

		h.acceptReport(reportBody(reportEntryJSON("panic-in-router")))
		waitFeedbackNotifications(t, h.server)
		if got := logs.all(); len(got) != 1 {
			t.Fatalf("router panic logs = %q, want 1", got)
		}
		requireNoText(t, "router panic log", logs.all(), panicSecret, hookSecret)

		// Also exercise the outer runner panic containment directly.
		runnerLogs := &hookLog{}
		runner := newFeedbackNotificationRunner(1, time.Second)
		if !runner.start(
			runnerLogs.logf,
			"Conveyor skipped feedback report notifications because all notification slots are busy. workspace=%s environment_id=%s report_id=%s",
			[]any{"alpha", "env-1", "rpt-1"},
			"Conveyor stopped feedback report notifications after an internal fault. workspace=%s environment_id=%s report_id=%s",
			[]any{"alpha", "env-1", "rpt-1"},
			func(context.Context) { panic(panicSecret) },
		) {
			t.Fatal("runner failed to start first job")
		}
		waitRunner(t, runner)
		wantFault := "Conveyor stopped feedback report notifications after an internal fault. workspace=alpha environment_id=env-1 report_id=rpt-1"
		if got := runnerLogs.all(); len(got) != 1 || got[0] != wantFault {
			t.Fatalf("runner panic logs = %q, want [%q]", got, wantFault)
		}
		requireNoText(t, "runner panic log", runnerLogs.all(), panicSecret, hookSecret)

		// Verify the single runner slot is reusable immediately after panic.
		ran := atomic.Bool{}
		if !runner.start(runnerLogs.logf, "skip", nil, "fault", nil, func(context.Context) { ran.Store(true) }) {
			t.Fatal("runner slot was not freed after panic")
		}
		waitRunner(t, runner)
		if !ran.Load() {
			t.Fatal("second runner job did not run")
		}

		// Server slot is reusable too.
		h.server.Store = h.st
		h.acceptReport(reportBody(reportEntryJSON("after-panic")))
		waitFeedbackNotifications(t, h.server)
		if emails := recorder.emails(); len(emails) != 1 {
			t.Fatalf("emails after panic recovery = %d, want 1", len(emails))
		}
	})
}

// TestFeedbackNotificationsIndependentOfRequestCancellation proves that
// cancelling the HTTP request context does not cancel the admitted off-request
// notification worker on either route.
func TestFeedbackNotificationsIndependentOfRequestCancellation(t *testing.T) {
	t.Parallel()
	const waitLimit = time.Second

	t.Run("report route", func(t *testing.T) {
		t.Parallel()
		h := newFeedbackHarness(t)
		notifier, recorder := hookNotifier(h.st)
		feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
		blocked, release := newBlockingFeedbackNotificationStore(h.st)
		unlock := releaseOnce(release)
		defer func() {
			unlock()
			waitFeedbackNotifications(t, h.server)
		}()
		h.server.Store = blocked
		h.server.Notifier = notifier
		h.advance(feedbackSignalWindow)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, environmentReportPath, strings.NewReader(reportBody(reportEntryJSON("cancel-independent-report"))))
		req.Header.Set("Authorization", "Bearer "+h.key.Value)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s, want 202", rec.Code, rec.Body)
		}
		waitSignal(t, blocked.entered, waitLimit, "report notification read entry")
		cancelReq()
		unlock()
		waitFeedbackNotifications(t, h.server)
		if emails := recorder.emails(); len(emails) != 1 {
			t.Fatalf("emails after request cancel = %d, want 1", len(emails))
		}
	})

	t.Run("reply route", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, roomy)
		notifier, recorder := hookNotifier(h.st)
		feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
		blocked, release := newBlockingFeedbackNotificationStore(h.double)
		unlock := releaseOnce(release)
		defer func() {
			unlock()
			waitFeedbackNotifications(t, h.server)
		}()
		h.server.Store = blocked
		h.server.Notifier = notifier

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/v1/reply/messages", strings.NewReader(replyMessageBody(h.link.Value, store.ReplyMessageProblem, "Cancel-independent reply.")))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s, want 202", rec.Code, rec.Body)
		}
		waitSignal(t, blocked.entered, waitLimit, "reply notification crate read entry")
		cancelReq()
		unlock()
		waitFeedbackNotifications(t, h.server)
		if emails := recorder.emails(); len(emails) != 1 {
			t.Fatalf("emails after request cancel = %d, want 1", len(emails))
		}
	})
}
