package storetest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// SummaryForge replaces GitHub and its App for the verification summary job.
type SummaryForge struct {
	Read   func(context.Context, string, int) (github.VerificationPullRequest, error)
	Write  func(context.Context, string, int, string) error
	Apps   store.WorkspaceGitHubAppStore
	Client *github.AppClient
}

// runVerificationSummaryRetry proves how a verification summary's delivery
// stops, how a person retries it, and that no lock is held during a GitHub
// call. Each case gets its own workspace, because a reconcile pass acts on
// every row of one.
func runVerificationSummaryRetry(t *testing.T, fresh func(*testing.T) Fixture) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, func(*testing.T) Fixture)
	}{
		{"SummaryWindow", runSummaryWindow},
		{"SummaryPolicy", runSummaryPolicy},
		{"SummaryDue", runSummaryDue},
		{"SummaryAlarm", runSummaryAlarm},
		{"SummaryActs", runSummaryActs},
		{"SummaryMoved", runSummaryMoved},
		{"SummaryMarkers", runSummaryMarkers},
		{"SummaryReplay", runSummaryReplay},
		{"SummaryBusy", runSummaryBusy},
		{"SummaryHeldTask", runSummaryHeldTask},
		{"SummaryRaces", runSummaryRaces},
		{"SummaryBlockedReader", runSummaryBlockedReader},
		{"SummaryAttempt", runSummaryAttempt},
		{"SummaryHandoff", runSummaryHandoff},
		{"SummaryAppAccess", runSummaryAppAccess},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, fresh) })
	}
}

// summaryRoundDelay is the wait before the automatic round.
const summaryRoundDelay = 15 * time.Minute

// summaryProviderText stands for GitHub's own error text, which no row, event
// or read may carry.
const summaryProviderText = "private-provider-text"

var summaryAppKey = sync.OnceValues(func() (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), nil
})

// summaryRemote is the GitHub of one case: the pull request bodies, the head
// they are at, and every call in order. hook runs inside each call with nothing
// locked. access is the status of the App's repository list, where zero serves
// it, and refused counts the lists that it refused.
type summaryRemote struct {
	mu      sync.Mutex
	bodies  map[int]string
	head    string
	failing bool
	access  int
	refused int
	calls   []string
	hook    func(call string)
}

func (r *summaryRemote) called(name string) {
	r.mu.Lock()
	r.calls = append(r.calls, name)
	hook := r.hook
	r.mu.Unlock()
	if hook != nil {
		hook(name)
	}
}

func (r *summaryRemote) trace() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls, " ")
}

func (r *summaryRemote) set(change func(*summaryRemote)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r)
}

type summaryApps struct {
	store.WorkspaceGitHubAppStore
	app    core.WorkspaceGitHubAppCredential
	remote *summaryRemote
}

func (a summaryApps) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	a.remote.called("app")
	return a.app, nil
}

const summaryRepository = "fixture/summary"

func newSummaryRemote(t *testing.T, x Fixture) (*summaryRemote, queue.Registration) {
	t.Helper()
	if x.SummaryWorker == nil {
		t.Fatal("the fixture must provide SummaryWorker for the verification summary cases")
	}
	key, err := summaryAppKey()
	requireOK(t, err)
	remote := &summaryRemote{bodies: map[int]string{}, head: strings.Repeat("a", 40)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote.mu.Lock()
		access := remote.access
		if access != 0 && r.URL.Path == "/installation/repositories" {
			remote.refused++
			remote.mu.Unlock()
			w.WriteHeader(access)
			fmt.Fprintf(w, `{"message":%q}`, summaryProviderText)
			return
		}
		remote.mu.Unlock()
		switch r.URL.Path {
		case "/app/installations/12":
			fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"fixture"}}`)
		case "/app/installations/12/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fixture-installation-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)})
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"`+summaryRepository+`"}]}`)
		default:
			t.Errorf("unexpected App request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	registration := x.SummaryWorker(x.Backend, x.Config, SummaryForge{
		Read: func(_ context.Context, _ string, number int) (github.VerificationPullRequest, error) {
			remote.called("read")
			remote.mu.Lock()
			defer remote.mu.Unlock()
			if remote.failing {
				return github.VerificationPullRequest{}, errors.New(summaryProviderText)
			}
			pr := github.VerificationPullRequest{Number: number, Body: remote.bodies[number]}
			pr.Head.SHA = remote.head
			return pr, nil
		},
		Write: func(_ context.Context, _ string, number int, body string) error {
			remote.called("write")
			remote.mu.Lock()
			defer remote.mu.Unlock()
			remote.bodies[number] = body
			return nil
		},
		Apps: summaryApps{remote: remote, app: core.WorkspaceGitHubAppCredential{
			WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: x.Workspace, AppID: 41, AppSlug: "fixture", ClientID: "client", InstallationID: 12, InstallationAccount: "fixture"},
			PrivateKey:               key,
		}},
		Client: github.NewAppClient(server.Client(), server.URL),
	})
	return remote, registration
}

// summaryCase is one pull request's delivery with the daemon's worker over it.
type summaryCase struct {
	deliveryCase
	remote *summaryRemote
	worker queue.Registration
}

// newSummaryCase plans the first summary of a new task's pull request, in a
// workspace that allows bound automatic rounds.
func newSummaryCase(t *testing.T, x Fixture, bound int) summaryCase {
	t.Helper()
	setAutomaticRecoveryBound(t, x.Backend, x.Context, bound)
	remote, worker := newSummaryRemote(t, x)
	v := newVerificationFixture(t, x, true)
	obligation := store.VerificationObligation{ID: "summary", Description: "Observe the test state", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "summary", Kind: "script", Argv: []string{"true"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only observation"}}
	registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
	v.subject = core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
	v.start(t, "summary-start")
	// The attempt's execution report lets perform finish the verification later
	// without writing evidence, which would plan another summary.
	zero, no := 0, false
	at := time.Now().UTC().Format(time.RFC3339Nano)
	report := v.envelope("summary-report", "summary-report", "")
	report.Type = "execution_report"
	report.Payload = core.JSONPayload(core.ExecutionReportPayload{Argv: []string{"true"}, Tool: "true", ToolVersion: "1", Runtime: "fixture", StartedAt: at, EndedAt: at, ExitCode: &zero, TimedOut: &no, Cancelled: &no, StdoutSHA256: strings.Repeat("a", 64), StderrSHA256: strings.Repeat("b", 64), StdoutTruncated: &no, StderrTruncated: &no})
	v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: report.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(report)}})
	return summaryCase{deliveryCase: planDeliveryCase(t, x, v, summaryRepository, 7001), remote: remote, worker: worker}
}

// another plans the first summary of one more pull request of the same task.
func (c summaryCase) another(t *testing.T, number int) summaryCase {
	t.Helper()
	return summaryCase{deliveryCase: addDeliveryCase(t, c.x, c.v, summaryRepository, number), remote: c.remote, worker: c.worker}
}

func (c summaryCase) at(now time.Time) context.Context {
	return store.WithVerificationDeliveryClock(c.v.ctx, func() time.Time { return now })
}

func (c summaryCase) queueJob(attempt int) queue.Job {
	raw, err := json.Marshal(c.args)
	if err != nil {
		panic(err)
	}
	return queue.Job{WorkspaceID: c.x.Workspace, ID: string(c.stream), Kind: c.args.Kind(), Args: raw, Attempt: attempt, MaxAttempts: 5}
}

// try runs one attempt of the daemon's delivery job at now.
func (c summaryCase) try(now time.Time, attempt int) error {
	return c.worker.Handle(c.at(now), c.queueJob(attempt))
}

// failUnsettled runs a round of five attempts that GitHub refuses at now and
// leaves the round's queue job unfinished.
func (c summaryCase) failUnsettled(t *testing.T, now time.Time) core.VerificationDelivery {
	t.Helper()
	c.remote.set(func(r *summaryRemote) { r.failing = true })
	for attempt := 1; attempt <= 5; attempt++ {
		if d := c.read(t); d.State == "failed" {
			t.Fatalf("the round ended before attempt %d: %+v", attempt, d)
		}
		if err := c.try(now, attempt); err == nil {
			t.Fatalf("refused attempt %d reported success", attempt)
		}
	}
	c.remote.set(func(r *summaryRemote) { r.failing = false })
	d := c.read(t)
	if d.State != "failed" || d.ErrorClass != "forge" || d.CycleAttempts != 5 || strings.Contains(string(verificationBytes(d)), summaryProviderText) {
		t.Fatalf("after a refused round: %+v", d)
	}
	return d
}

func (c summaryCase) failRound(t *testing.T, now time.Time) core.VerificationDelivery {
	t.Helper()
	d := c.failUnsettled(t, now)
	c.settle(t)
	return d
}

func (c summaryCase) reconcileOK(t *testing.T, now time.Time) {
	t.Helper()
	err, _ := c.reconcileRetryingBusy(t, now, nil)
	requireOK(t, err)
}

// events returns the task's events of one kind.
func (c summaryCase) events(t *testing.T, kind string) []core.Event {
	t.Helper()
	var out []core.Event
	for _, event := range listEventsOK(t, c.x.Backend, c.v.ctx, c.v.access.TaskID) {
		if event.Kind == kind {
			out = append(out, event)
		}
	}
	return out
}

// alert is the stop the task's activity marker states, which must equal the
// fold of the whole ledger. nil means that no summary is stopped.
func (c summaryCase) alert(t *testing.T) *store.ForgeFailure {
	t.Helper()
	events := listEventsOK(t, c.x.Backend, c.v.ctx, c.v.access.TaskID)
	if strings.Contains(string(verificationBytes(events)), summaryProviderText) {
		t.Fatal("an event carries GitHub's own text")
	}
	want := store.LatestForgeFailure(events)
	markers, err := c.x.Backend.ListActivityMarkers(c.v.ctx)
	requireOK(t, err)
	for _, marker := range markers {
		if marker.TaskID != c.v.access.TaskID {
			continue
		}
		if string(verificationBytes(marker.ForgeFailure)) != string(verificationBytes(want)) {
			t.Fatalf("marker\n got %s\nwant %s", verificationBytes(marker.ForgeFailure), verificationBytes(want))
		}
		return marker.ForgeFailure
	}
	t.Fatal("the task has no marker")
	return nil
}

func (c summaryCase) requireStopped(t *testing.T, label string, rounds int) {
	t.Helper()
	if d := c.read(t); d.State != "failed" || d.NextAttemptAt != nil {
		t.Fatalf("%s: row is not stopped: %+v", label, d)
	}
	got := c.alert(t)
	if got == nil || got.VerificationDelivery == nil || got.Category != "forge" || got.Detail != "GitHub publication could not be verified." ||
		got.VerificationDelivery.PRKey != store.VerificationDeliveryKey(c.args.Repository, c.args.PullRequestNumber) || got.VerificationDelivery.AutomaticRounds != rounds {
		t.Fatalf("%s: alert %s, want this pull request with %d automatic rounds", label, verificationBytes(got), rounds)
	}
}

func (c summaryCase) requireNoAlert(t *testing.T, label string) {
	t.Helper()
	if got := c.alert(t); got != nil {
		t.Fatalf("%s: alert %s, want none", label, verificationBytes(got))
	}
}

// snapshotAll is everything a refused or idle act must leave alone: the row,
// the task's ledger and the queue job's head.
func (c summaryCase) snapshotAll(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%s\n%s\n%d", verificationBytes(c.read(t)), verificationBytes(listEventsOK(t, c.x.Backend, c.v.ctx, c.v.access.TaskID)), c.job(t).Head)
}

// nextRetry is the workspace's next stored deadline after after, or zero.
func (c summaryCase) nextRetry(t *testing.T, after time.Time) time.Time {
	t.Helper()
	at, _, err := c.x.Backend.NextDeadline(c.v.ctx, after)
	requireOK(t, err)
	return at
}

// perform moves the task out of running to state.
func (c summaryCase) perform(t *testing.T, state core.TaskState) {
	t.Helper()
	if state == core.TaskApproved || state == core.TaskMerged {
		// A review accepts only a verified task, so its verification ends first.
		zero := 0
		c.v.apply(t, store.VerificationCommand{Kind: store.VerificationTerminateAttempt, Attempt: &store.VerificationAttempt{State: "succeeded", ExitCode: &zero}})
		c.v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: verificationFixtureCoverage(c.v.snapshot(t))}})
		if _, err := taskops.New(c.x.Backend).Perform(c.v.ctx, c.v.access.TaskID, taskops.Command{Kind: core.TaskDispatchStart}); err != nil {
			t.Fatal(err)
		}
	}
	command, ok := map[core.TaskState]taskops.Command{
		core.TaskQueued:   {Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true},
		core.TaskApproved: {Kind: core.TaskReviewAccept},
		core.TaskAwaiting: {Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true},
		core.TaskParked:   {Kind: core.TaskTriagePark},
		core.TaskMerged:   {Kind: core.TaskMergeRecover},
		core.TaskClosed:   {Kind: core.TaskCancel},
	}[state]
	if ok {
		_, err := taskops.New(c.x.Backend).Perform(c.v.ctx, c.v.access.TaskID, command)
		requireOK(t, err)
	}
	task, err := c.x.Backend.GetTask(c.v.ctx, c.v.access.TaskID)
	requireOK(t, err)
	if task.State != state {
		t.Fatalf("task is %s, want %s", task.State, state)
	}
}

// summaryStates lists every task state a delivery can meet and whether it
// allows the automatic round.
var summaryStates = []struct {
	state   core.TaskState
	allowed bool
}{
	{core.TaskRunning, true}, {core.TaskQueued, true}, {core.TaskApproved, true},
	{core.TaskAwaiting, false}, {core.TaskParked, false}, {core.TaskMerged, false}, {core.TaskClosed, false},
}

func summaryStart() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func (c summaryCase) person(name string) context.Context {
	return store.WithActor(c.v.ctx, store.Actor{ID: store.UserActorID(name), Role: core.ActorUser})
}

func (c summaryCase) retry(ctx context.Context, requestID string) ([]string, error) {
	return store.RetryVerificationDeliveries(ctx, c.x.Backend, c.v.access.TaskID, requestID)
}

func requireDeliveryRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.Code != code || refusal.Unchanged != "Conveyor changed nothing." || refusal.NextStep == nil {
		t.Fatalf("refusal %v, want %s", err, code)
	}
}

// One automatic round per recovery window: the second failed round stops for
// good while the window is open, and gets a round again once it ended.
func runSummaryWindow(t *testing.T, fresh func(*testing.T) Fixture) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
		again  bool
	}{{"just before the window ends", -time.Microsecond, false}, {"when the window ends", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSummaryCase(t, fresh(t), 1)
			window := automaticRecoveryWindow(t, c.x.Backend, c.v.ctx)
			start := summaryStart()
			first := c.failRound(t, start)
			due := start.Add(summaryRoundDelay)
			if first.NextAttemptAt == nil || !first.NextAttemptAt.Equal(due) || !first.AutomaticReenqueueAt.IsZero() {
				t.Fatalf("after the first round: %+v", first)
			}
			c.requireNoAlert(t, "a scheduled round")
			before := c.snapshotAll(t)
			c.reconcileOK(t, due.Add(-time.Microsecond))
			if after := c.snapshotAll(t); after != before {
				t.Fatalf("a pass before the retry time changed\n%s\nto\n%s", before, after)
			}
			c.reconcileOK(t, due)
			retried := c.read(t)
			if retried.State != "pending" || retried.CycleAttempts != 0 || retried.Attempts != 5 || retried.NextAttemptAt != nil || !retried.AutomaticReenqueueAt.Equal(due) || !c.job(t).Active() {
				t.Fatalf("after the automatic round started: %+v job %+v", retried, c.job(t))
			}
			c.requireNoAlert(t, "an automatic round")
			failedAt := due.Add(window + tc.offset)
			second := c.failRound(t, failedAt)
			if tc.again {
				if second.NextAttemptAt == nil || !second.NextAttemptAt.Equal(failedAt.Add(summaryRoundDelay)) {
					t.Fatalf("a round that failed after the window ended: %+v", second)
				}
				c.requireNoAlert(t, "a new window")
				c.reconcileOK(t, *second.NextAttemptAt)
				if d := c.read(t); d.State != "pending" || !d.AutomaticReenqueueAt.Equal(*second.NextAttemptAt) {
					t.Fatalf("the new window's round: %+v", d)
				}
				return
			}
			c.requireStopped(t, "second failed round", 1)
			stopped := c.snapshotAll(t)
			for _, later := range []time.Duration{summaryRoundDelay, 3 * window} {
				c.reconcileOK(t, failedAt.Add(later))
				if after := c.snapshotAll(t); after != stopped {
					t.Fatalf("a pass %s after the stop changed\n%s\nto\n%s", later, stopped, after)
				}
			}
			// A person's retry opens a window of its own.
			_, err := c.retry(c.person("usr-window"), "window-1")
			requireOK(t, err)
			if d := c.read(t); d.State != "pending" || !d.AutomaticReenqueueAt.IsZero() {
				t.Fatalf("after the person's retry: %+v", d)
			}
			if d := c.failRound(t, failedAt.Add(time.Minute)); d.NextAttemptAt == nil {
				t.Fatalf("the person's round got no automatic round: %+v", d)
			}
		})
	}
}

// At the fifth failure the automatic round is scheduled only when the policy
// and the task's state allow it. Otherwise the summary stops at once.
func runSummaryPolicy(t *testing.T, fresh func(*testing.T) Fixture) {
	check := func(t *testing.T, bound int, state core.TaskState, allowed bool) {
		c := newSummaryCase(t, fresh(t), bound)
		c.perform(t, state)
		start := summaryStart()
		d := c.failRound(t, start)
		if allowed {
			if d.NextAttemptAt == nil || !d.NextAttemptAt.Equal(start.Add(summaryRoundDelay)) {
				t.Fatalf("no automatic round scheduled: %+v", d)
			}
			c.requireNoAlert(t, "a scheduled round")
			return
		}
		c.requireStopped(t, "a round that may not repeat", 0)
		stopped := c.snapshotAll(t)
		c.reconcileOK(t, start.Add(2*summaryRoundDelay))
		if after := c.snapshotAll(t); after != stopped {
			t.Fatalf("a pass after the stop changed\n%s\nto\n%s", stopped, after)
		}
	}
	t.Run("bound zero", func(t *testing.T) { check(t, 0, core.TaskRunning, false) })
	for _, tc := range summaryStates {
		t.Run(string(tc.state), func(t *testing.T) { check(t, 1, tc.state, tc.allowed) })
	}
}

// The rule is read again when the automatic round is due, so a task that
// reached a gate or an end in between, or a bound that became zero, stops the
// summary and leaves no retry time that comes due again.
func runSummaryDue(t *testing.T, fresh func(*testing.T) Fixture) {
	check := func(t *testing.T, change func(*testing.T, summaryCase), allowed bool) summaryCase {
		c := newSummaryCase(t, fresh(t), 1)
		start := summaryStart()
		scheduled := c.failRound(t, start)
		if scheduled.NextAttemptAt == nil {
			t.Fatalf("no automatic round scheduled: %+v", scheduled)
		}
		if at := c.nextRetry(t, start); !at.Equal(*scheduled.NextAttemptAt) {
			t.Fatalf("next stored deadline %s, want %s", at, scheduled.NextAttemptAt)
		}
		change(t, c)
		job := c.job(t)
		c.reconcileOK(t, *scheduled.NextAttemptAt)
		if allowed {
			if d := c.read(t); d.State != "pending" || !c.job(t).Active() {
				t.Fatalf("a due round did not start: %+v", d)
			}
			return c
		}
		c.requireStopped(t, "a due round that may not start", 0)
		if after := c.job(t); after.Head != job.Head {
			t.Fatalf("a stopped summary got a job: before %+v after %+v", job, after)
		}
		if at := c.nextRetry(t, start); at.Equal(*scheduled.NextAttemptAt) {
			t.Fatal("the stopped summary still has a stored deadline")
		}
		stopped := c.snapshotAll(t)
		c.reconcileOK(t, scheduled.NextAttemptAt.Add(time.Hour))
		if after := c.snapshotAll(t); after != stopped {
			t.Fatalf("a later pass changed\n%s\nto\n%s", stopped, after)
		}
		return c
	}
	for _, tc := range summaryStates {
		t.Run(string(tc.state), func(t *testing.T) {
			c := check(t, func(t *testing.T, c summaryCase) { c.perform(t, tc.state) }, tc.allowed)
			if tc.state != core.TaskAwaiting {
				return
			}
			// Leaving the gate starts nothing by itself.
			_, err := taskops.New(c.x.Backend).Perform(c.v.ctx, c.v.access.TaskID, taskops.Command{Kind: core.TaskInterventionRedirect, NextStage: core.StageImplement, ProjectStages: true})
			requireOK(t, err)
			row := string(verificationBytes(c.read(t)))
			c.reconcileOK(t, summaryStart().Add(48*time.Hour))
			if after := string(verificationBytes(c.read(t))); after != row {
				t.Fatalf("leaving the gate changed the stopped row\n%s\nto\n%s", row, after)
			}
		})
	}
	t.Run("bound became zero", func(t *testing.T) {
		check(t, func(t *testing.T, c summaryCase) { setAutomaticRecoveryBound(t, c.x.Backend, c.x.Context, 0) }, false)
	})
}

// The failed round raises the automatic round's time as a deadline notice, so
// the alarm wakes for it, and the store states the same time.
func runSummaryAlarm(t *testing.T, fresh func(*testing.T) Fixture) {
	c := newSummaryCase(t, fresh(t), 1)
	notices := c.x.Backend.Changes().Subscribe(c.x.Workspace, changes.Deadline)
	defer notices.Close()
	start := summaryStart()
	scheduled := c.failRound(t, start)
	due := *scheduled.NextAttemptAt
	// A backend with peers can echo another deadline without its time. The hub
	// folds the two into one notice without a time, which means "read the stored
	// deadline now" and so finds the same time.
	for {
		if n := awaitNotice(t, notices, "deadline notice of the automatic round"); n.At.Equal(due) || n.At.IsZero() && c.x.Backend.IsDurable() {
			break
		}
	}
	failed := c.events(t, store.VerificationDeliveryFailedEvent)
	if len(failed) != 1 {
		t.Fatalf("%d failed rounds recorded, want 1", len(failed))
	}
	if n, raised := store.EventDeadlineNotice(c.x.Workspace, failed[0].Kind, failed[0].Payload, failed[0].At); !raised || !n.At.Equal(due) {
		t.Fatalf("the stored event raises %+v, want the deadline %s", n, due)
	}
	if at := c.nextRetry(t, start); !at.Equal(due) {
		t.Fatalf("next stored deadline %s, want %s", at, due)
	}
	c.reconcileOK(t, due)
	c.failRound(t, due.Add(time.Minute))
	c.requireStopped(t, "second failed round", 1)
	if at := c.nextRetry(t, start); at.After(start) && !at.After(due.Add(time.Hour)) && at.Sub(due).Abs() < summaryRoundDelay {
		// The claimed verify order keeps deadlines of its own, so only a time
		// near the summary's retry would be the summary's.
		if at.Equal(due) || at.Equal(due.Add(time.Minute+summaryRoundDelay)) {
			t.Fatalf("a stopped summary keeps the deadline %s", at)
		}
	}
}

// The ledger names who started each round: Conveyor for the automatic one,
// which the factory's acts list, and the person for theirs, which they do not.
func runSummaryActs(t *testing.T, fresh func(*testing.T) Fixture) {
	c := newSummaryCase(t, fresh(t), 1)
	start := summaryStart()
	scheduled := c.failRound(t, start)
	due := *scheduled.NextAttemptAt
	c.reconcileOK(t, due)
	c.failRound(t, due.Add(time.Minute))
	ids, err := c.retry(c.person("usr-acts"), "acts-1")
	requireOK(t, err)
	if !reflect.DeepEqual(ids, []string{scheduled.ID}) {
		t.Fatalf("retried %v, want %s", ids, scheduled.ID)
	}
	type retry struct {
		DeliveryID string    `json:"delivery_id"`
		Automatic  *bool     `json:"automatic"`
		RequestID  string    `json:"request_id"`
		Window     time.Time `json:"window_started_at"`
	}
	got := c.events(t, store.VerificationDeliveryRetryEvent)
	if len(got) != 2 {
		t.Fatalf("%d retry events, want 2", len(got))
	}
	// The person's clock is the wall clock here and the pass's is ahead, so the
	// flag tells the two apart, not their order.
	var automatic, manual *core.Event
	for i := range got {
		var payload retry
		requireOK(t, json.Unmarshal(got[i].Payload, &payload))
		if payload.Automatic == nil || payload.DeliveryID != scheduled.ID || payload.RequestID == "" {
			t.Fatalf("retry event payload: %s", got[i].Payload)
		}
		if *payload.Automatic {
			automatic = &got[i]
			if !payload.Window.Equal(due) {
				t.Fatalf("automatic round's window started at %s, want %s", payload.Window, due)
			}
		} else {
			manual = &got[i]
			if payload.RequestID != "acts-1" {
				t.Fatalf("the person's request ID: %s", got[i].Payload)
			}
		}
	}
	if automatic == nil || automatic.ActorRole != core.ActorSystem || automatic.ActorID != store.AutomaticPublicationActor(c.v.access.TaskID).ID {
		t.Fatalf("automatic retry event: %+v", automatic)
	}
	if manual == nil || manual.ActorRole != core.ActorUser || manual.ActorID != store.UserActorID("usr-acts") {
		t.Fatalf("person's retry event: %+v", manual)
	}
	acts, err := c.x.Backend.ListFactoryActs(c.v.ctx, start.Add(-time.Hour), 100)
	requireOK(t, err)
	var listed []int64
	for _, act := range acts {
		if act.TaskID == c.v.access.TaskID && act.Kind == store.VerificationDeliveryRetryEvent {
			if !act.Automatic {
				t.Fatalf("factory act: %+v", act)
			}
			listed = append(listed, act.ID)
		}
	}
	if !reflect.DeepEqual(listed, []int64{automatic.ID}) {
		t.Fatalf("factory acts list retries %v, want only the automatic one %d", listed, automatic.ID)
	}
}

// A summary whose pull request moved on is never retried by Conveyor and asks
// nobody, though a person can retry it. A refused summary beside it alerts.
func runSummaryMoved(t *testing.T, fresh func(*testing.T) Fixture) {
	c := newSummaryCase(t, fresh(t), 1)
	c.remote.set(func(r *summaryRemote) { r.head = strings.Repeat("b", 40) })
	start := summaryStart()
	requireOK(t, c.try(start, 1))
	c.settle(t)
	moved := c.read(t)
	if moved.State != "failed" || moved.ErrorClass != "head_mismatch" || moved.NextAttemptAt != nil || moved.ObservedHead != strings.Repeat("b", 40) {
		t.Fatalf("after the head moved: %+v", moved)
	}
	c.requireNoAlert(t, "a moved head")
	if failed := c.events(t, store.VerificationDeliveryFailedEvent); len(failed) != 0 {
		t.Fatalf("a moved head recorded %d stops", len(failed))
	}
	before := c.snapshotAll(t)
	c.reconcileOK(t, start.Add(72*time.Hour))
	if after := c.snapshotAll(t); after != before {
		t.Fatalf("a pass changed a moved-head failure\n%s\nto\n%s", before, after)
	}
	setAutomaticRecoveryBound(t, c.x.Backend, c.x.Context, 0)
	refused := c.another(t, 7002)
	refused.failRound(t, summaryStart())
	refused.requireStopped(t, "a refused summary", 0)
	ids, err := c.retry(c.person("usr-moved"), "moved-1")
	requireOK(t, err)
	if len(ids) != 2 {
		t.Fatalf("retried %v, want the moved-head and the refused summary", ids)
	}
	if d := c.read(t); d.State != "pending" || !c.job(t).Active() {
		t.Fatalf("a person's retry of a moved head: %+v", d)
	}
	c.remote.set(func(r *summaryRemote) { r.head = strings.Repeat("a", 40) })
	requireOK(t, c.try(summaryStart(), 1))
	if d := c.read(t); d.State != "published" {
		t.Fatalf("after the head came back: %+v", d)
	}
}

// The cached marker and the page revision follow every stop and every end of
// one, for each pull request alone.
func runSummaryMarkers(t *testing.T, fresh func(*testing.T) Fixture) {
	first := newSummaryCase(t, fresh(t), 0)
	last := first.another(t, 7002)
	person := first.person("usr-markers")
	pages, ok := first.x.Backend.(store.EventPageReviser)
	if !ok {
		t.Fatal("the backend states no page revision")
	}
	revision := func() store.EventPageRevision {
		t.Helper()
		got, err := pages.EventPageRevision(first.v.ctx, first.v.access.TaskID)
		requireOK(t, err)
		return got
	}
	now := summaryStart()
	step := func(label string, act func(), check func(string)) {
		t.Helper()
		// Two warm reads agree, and the revision a conditional read compares
		// stays put between them.
		before := revision()
		one, two := first.alert(t), first.alert(t)
		if string(verificationBytes(one)) != string(verificationBytes(two)) || revision() != before {
			t.Fatalf("%s: a read changed the answer", label)
		}
		now = now.Add(time.Minute)
		act()
		if revision() == before {
			t.Fatalf("%s: the page revision did not change", label)
		}
		check(label)
	}
	step("the first pull request stops", func() { first.failRound(t, now) }, func(label string) { first.requireStopped(t, label, 0) })
	step("the last pull request stops", func() { last.failRound(t, now) }, func(label string) { last.requireStopped(t, label, 0) })
	step("a newer summary replaces the last pull request's", func() {
		e := last.v.envelope("markers-newer", "markers-newer-key", "newer state")
		last.v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}})
	}, func(label string) { first.requireStopped(t, label, 0) })
	retryAt := func(requestID string) {
		t.Helper()
		_, err := store.RetryVerificationDeliveries(store.WithVerificationDeliveryClock(person, func() time.Time { return now }), first.x.Backend, first.v.access.TaskID, requestID)
		requireOK(t, err)
	}
	step("a person retries the first pull request's", func() { retryAt("markers-1") }, func(label string) { first.requireNoAlert(t, label) })
	step("the retried summary is published", func() { requireOK(t, first.try(now, 1)) }, func(label string) {
		if d := first.read(t); d.State != "published" {
			t.Fatalf("%s: %+v", label, d)
		}
		first.requireNoAlert(t, label)
	})
}

// A repeated request of the same person gets the first answer and changes
// nothing, even after the retried round failed again. The same request ID of
// another person is a request of its own.
func runSummaryReplay(t *testing.T, fresh func(*testing.T) Fixture) {
	c := newSummaryCase(t, fresh(t), 0)
	other := c.another(t, 7002)
	start := summaryStart()
	c.failRound(t, start)
	other.failRound(t, start)
	first, err := c.retry(c.person("usr-one"), "replay-1")
	requireOK(t, err)
	want := []string{c.read(t).ID, other.read(t).ID}
	if store.VerificationDeliveryKey(c.args.Repository, c.args.PullRequestNumber) > store.VerificationDeliveryKey(other.args.Repository, other.args.PullRequestNumber) {
		want[0], want[1] = want[1], want[0]
	}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("retried %v, want %v in pull-request order", first, want)
	}
	c.settle(t)
	later := summaryStart()
	c.failRound(t, later)
	c.requireStopped(t, "the retried round", 0)
	before := c.snapshotAll(t)
	again, err := c.retry(c.person("usr-one"), "replay-1")
	requireOK(t, err)
	if !reflect.DeepEqual(again, first) {
		t.Fatalf("repeated request answered %v, want %v", again, first)
	}
	if after := c.snapshotAll(t); after != before {
		t.Fatalf("a repeated request changed\n%s\nto\n%s", before, after)
	}
	fromOther, err := c.retry(c.person("usr-two"), "replay-1")
	requireOK(t, err)
	if !reflect.DeepEqual(fromOther, []string{c.read(t).ID}) || c.read(t).State != "pending" {
		t.Fatalf("another person's request retried %v: %+v", fromOther, c.read(t))
	}
}

// A retry whose old job is still finishing changes nothing at all, for a person
// and for the automatic pass, and works once that job ended.
func runSummaryBusy(t *testing.T, fresh func(*testing.T) Fixture) {
	t.Run("person", func(t *testing.T) {
		a := newSummaryCase(t, fresh(t), 0)
		b := a.another(t, 7002)
		if store.VerificationDeliveryKey(a.args.Repository, a.args.PullRequestNumber) > store.VerificationDeliveryKey(b.args.Repository, b.args.PullRequestNumber) {
			a, b = b, a
		}
		start := summaryStart()
		a.failRound(t, start)
		b.failUnsettled(t, start)
		first, last := a.snapshotAll(t), b.snapshotAll(t)
		_, err := a.retry(a.person("usr-busy"), "busy-1")
		requireDeliveryRefusal(t, err, store.VerificationDeliveryBusyCode)
		if a.snapshotAll(t) != first || b.snapshotAll(t) != last {
			t.Fatal("a refused retry changed part of the batch")
		}
		b.settle(t)
		ids, err := a.retry(a.person("usr-busy"), "busy-1")
		requireOK(t, err)
		if len(ids) != 2 || a.read(t).State != "pending" || b.read(t).State != "pending" || !a.job(t).Active() || !b.job(t).Active() {
			t.Fatalf("after the old job ended: %v", ids)
		}
		// Both run now, so nothing failed.
		before := a.snapshotAll(t)
		_, err = a.retry(a.person("usr-busy"), "busy-2")
		requireDeliveryRefusal(t, err, store.VerificationDeliveryNotFailedCode)
		if a.snapshotAll(t) != before {
			t.Fatal("a refused retry of a running summary changed it")
		}
	})
	t.Run("automatic", func(t *testing.T) {
		c := newSummaryCase(t, fresh(t), 1)
		scheduled := c.failUnsettled(t, summaryStart())
		before := c.snapshotAll(t)
		if err, _ := c.reconcile(t, *scheduled.NextAttemptAt); !errors.Is(err, store.ErrVerificationDeliveryBusy) {
			t.Fatalf("a due round beside its old job returned %v, want the busy error", err)
		}
		if after := c.snapshotAll(t); after != before {
			t.Fatalf("a busy pass changed\n%s\nto\n%s", before, after)
		}
		c.settle(t)
		c.reconcileOK(t, *scheduled.NextAttemptAt)
		if d := c.read(t); d.State != "pending" || !c.job(t).Active() {
			t.Fatalf("after the old job ended: %+v", d)
		}
	})
}

// While an evidence write holds the task's row, a repair pass with a due round
// reports the key as busy and leaves nothing locked, so the write can still take
// the pull request's lock. The other order would have the two wait for each
// other. The pass starts the round once the row is free.
func runSummaryHeldTask(t *testing.T, fresh func(*testing.T) Fixture) {
	x := fresh(t)
	if !x.DeliveryPassSkipsHeldKeys {
		t.Skip("the memory store serializes every delivery command on one mutex")
	}
	if x.HoldTaskRow == nil || x.HoldDeliveryKey == nil {
		t.Fatal("fixture cannot hold a task's row and a delivery key")
	}
	c := newSummaryCase(t, x, 1)
	scheduled := c.failRound(t, summaryStart())
	before := c.snapshotAll(t)
	releaseRow := sync.OnceFunc(x.HoldTaskRow(t, c.v.ctx, c.v.access.TaskID))
	defer releaseRow()
	if err, _ := c.reconcile(t, *scheduled.NextAttemptAt); !errors.Is(err, store.ErrVerificationDeliveryBusy) {
		t.Fatalf("a pass beside a held task row returned %v, want the busy error", err)
	}
	// Well under the database's own lock timeout, so a lock the pass left
	// behind fails the case here.
	bounded, cancel := context.WithTimeout(c.v.ctx, 10*time.Second)
	defer cancel()
	x.HoldDeliveryKey(t, bounded, store.VerificationDeliveryKey(c.args.Repository, c.args.PullRequestNumber))()
	releaseRow()
	if after := c.snapshotAll(t); after != before {
		t.Fatalf("a busy pass changed\n%s\nto\n%s", before, after)
	}
	c.reconcileOK(t, *scheduled.NextAttemptAt)
	if d := c.read(t); d.State != "pending" || !c.job(t).Active() {
		t.Fatalf("after the row was free: %+v", d)
	}
}

// Concurrent acts on one failed summary start one round.
func runSummaryRaces(t *testing.T, fresh func(*testing.T) Fixture) {
	race := func(acts ...func() error) []error {
		gate := make(chan struct{})
		errs := make([]error, len(acts))
		var wg sync.WaitGroup
		for i, act := range acts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				errs[i] = act()
			}()
		}
		close(gate)
		wg.Wait()
		return errs
	}
	oneRound := func(t *testing.T, c summaryCase, job logqueue.Job) {
		t.Helper()
		if n := len(c.events(t, store.VerificationDeliveryRetryEvent)); n != 1 {
			t.Fatalf("%d rounds started, want 1", n)
		}
		if d := c.read(t); d.State != "pending" || c.job(t).Generation != job.Generation+1 {
			t.Fatalf("after the race: %+v job %+v", d, c.job(t))
		}
	}
	t.Run("two people", func(t *testing.T) {
		c := newSummaryCase(t, fresh(t), 0)
		c.failRound(t, summaryStart())
		job := c.job(t)
		errs := race(
			func() error { _, err := c.retry(c.person("usr-one"), "race-1"); return err },
			func() error { _, err := c.retry(c.person("usr-two"), "race-2"); return err },
		)
		if errs[0] == nil {
			errs[0], errs[1] = errs[1], errs[0]
		}
		requireOK(t, errs[1])
		requireDeliveryRefusal(t, errs[0], store.VerificationDeliveryNotFailedCode)
		oneRound(t, c, job)
	})
	t.Run("person and repair pass", func(t *testing.T) {
		c := newSummaryCase(t, fresh(t), 1)
		scheduled := c.failRound(t, summaryStart())
		job := c.job(t)
		// The two writers take the same locks, so neither may wait long.
		person, cancel := context.WithTimeout(c.person("usr-one"), 20*time.Second)
		defer cancel()
		errs := race(
			func() error { _, err := c.retry(person, "race-1"); return err },
			func() error {
				ctx, _ := c.reconcileContext(*scheduled.NextAttemptAt)
				return c.x.Backend.ReconcileVerificationDeliveries(ctx)
			},
		)
		if errs[0] != nil {
			requireDeliveryRefusal(t, errs[0], store.VerificationDeliveryNotFailedCode)
		}
		// A pass that met the person's retry skips the key and reports it. A
		// pass after the race has nothing left to start.
		if errs[1] != nil && !errors.Is(errs[1], store.ErrVerificationDeliveryBusy) {
			t.Fatal(errs[1])
		}
		c.reconcileOK(t, *scheduled.NextAttemptAt)
		oneRound(t, c, job)
	})
	t.Run("person and discard", func(t *testing.T) {
		c := newSummaryCase(t, fresh(t), 0)
		c.failRound(t, summaryStart())
		job := c.job(t)
		errs := race(
			func() error { _, err := c.retry(c.person("usr-one"), "race-1"); return err },
			func() error { return c.worker.Discarded(c.v.ctx, c.queueJob(5), summaryProviderText) },
		)
		requireOK(t, errs[0])
		requireOK(t, errs[1])
		// The discard either came first and kept the stop, or it met the new
		// round and stopped that one. Neither leaves a retry time.
		d := c.read(t)
		if n := len(c.events(t, store.VerificationDeliveryRetryEvent)); n != 1 || c.job(t).Generation != job.Generation+1 || d.NextAttemptAt != nil || d.State != "pending" && d.State != "failed" {
			t.Fatalf("after the race: %d rounds, %+v", n, d)
		}
		if d.State == "failed" {
			c.requireStopped(t, "a discard of the new round", 0)
		} else {
			c.requireNoAlert(t, "the new round")
		}
	})
}

// summaryCalls are the calls of one delivery that publishes.
var summaryCalls = []string{"app", "read", "write", "read"}

// blockAt makes the remote's nth call of the next run wait. reached closes when
// the call waits, and release lets it go.
func (c summaryCase) blockAt(n int) (reached chan struct{}, release func()) {
	reached, gate := make(chan struct{}), make(chan struct{})
	made := 0
	var once sync.Once
	c.remote.set(func(r *summaryRemote) {
		r.calls = nil
		r.hook = func(string) {
			// Only the worker under test calls the remote until the release.
			if made++; made == n {
				close(reached)
				<-gate
			}
		}
	})
	return reached, func() { once.Do(func() { close(gate) }) }
}

func awaitSummary[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
	panic("unreachable")
}

// While a delivery waits in any of its GitHub calls, an evidence write on the
// same task commits and another connection reads it and the new summary. The
// older delivery then stops without publishing, and the next job writes the
// newest summary last.
func runSummaryBlockedReader(t *testing.T, fresh func(*testing.T) Fixture) {
	for n := range summaryCalls {
		t.Run(fmt.Sprintf("call %d %s", n+1, summaryCalls[n]), func(t *testing.T) {
			c := newSummaryCase(t, fresh(t), 1)
			reached, release := c.blockAt(n + 1)
			defer release()
			worked := make(chan error, 1)
			go func() { worked <- c.try(summaryStart(), 1) }()
			awaitSummary(t, reached, "the blocked call")
			e := c.v.envelope("blocked-newer", "blocked-newer-key", "newer state")
			command := c.v.command(store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}})
			wrote := make(chan error, 1)
			go func() {
				_, err := c.x.Backend.ApplyVerification(c.v.ctx, command)
				wrote <- err
			}()
			requireOK(t, awaitSummary(t, wrote, "the evidence write during a GitHub call"))
			reader := c.x.Backend
			if c.x.ReopenVerification != nil {
				reader = c.x.ReopenVerification(t)
			} else if c.x.Backend.IsDurable() {
				t.Fatal("a durable backend lacks the second connection")
			}
			snapshot, err := reader.ReadVerification(c.v.ctx, c.v.access, c.v.contextID)
			requireOK(t, err)
			evidence, pending := false, false
			for _, item := range snapshot.Evidence {
				evidence = evidence || item.Envelope.ID == e.ID
			}
			for _, p := range snapshot.Publications {
				pending = pending || p.Delivery != nil && p.Delivery.Generation == 2 && p.Delivery.State == "pending"
			}
			if !evidence || !pending {
				t.Fatalf("another connection reads evidence=%t new summary=%t before the call returned", evidence, pending)
			}
			release()
			requireOK(t, awaitSummary(t, worked, "the older delivery's end"))
			if got := c.remote.trace(); got != strings.Join(summaryCalls[:n+1], " ") {
				t.Fatalf("the replaced delivery went on: %s", got)
			}
			if published := c.events(t, store.VerificationDeliveryPublishedEvent); len(published) != 0 {
				t.Fatal("the replaced delivery published")
			}
			newest := c.read(t)
			if newest.Generation != 2 || newest.State != "pending" || newest.Attempts != 0 {
				t.Fatalf("newest summary after the older one stopped: %+v", newest)
			}
			c.remote.set(func(r *summaryRemote) { r.hook = nil })
			requireOK(t, c.try(summaryStart(), 1))
			if d := c.read(t); d.State != "published" || d.Generation != 2 {
				t.Fatalf("the next job: %+v", d)
			}
			var body string
			c.remote.set(func(r *summaryRemote) { body = r.bodies[c.args.PullRequestNumber] })
			if github.VerificationBodyDigest(body, c.x.Workspace, c.v.access.TaskID) != newest.TargetDigest {
				t.Fatal("the pull request does not hold the newest summary last")
			}
		})
	}
}

// A job the queue replaced after a stuck call belongs to an older attempt of
// the same summary. Its late success saves nothing over the newer attempt.
func runSummaryAttempt(t *testing.T, fresh func(*testing.T) Fixture) {
	for n := range summaryCalls {
		t.Run(fmt.Sprintf("call %d %s", n+1, summaryCalls[n]), func(t *testing.T) {
			c := newSummaryCase(t, fresh(t), 1)
			reached, release := c.blockAt(n + 1)
			defer release()
			worked := make(chan error, 1)
			go func() { worked <- c.try(summaryStart(), 1) }()
			awaitSummary(t, reached, "the stuck call")
			c.remote.set(func(r *summaryRemote) { r.hook, r.failing = nil, true })
			if err := c.try(summaryStart(), 2); err == nil {
				t.Fatal("the rescued attempt reported success")
			}
			c.remote.set(func(r *summaryRemote) { r.failing = false })
			rescued := c.read(t)
			if rescued.State != "retrying" || rescued.Attempts != 2 || rescued.ErrorClass != "forge" {
				t.Fatalf("after the rescued attempt: %+v", rescued)
			}
			before := c.snapshotAll(t)
			release()
			requireOK(t, awaitSummary(t, worked, "the stuck job's end"))
			if after := c.snapshotAll(t); after != before {
				t.Fatalf("the older attempt changed\n%s\nto\n%s", before, after)
			}
			requireOK(t, c.try(summaryStart(), 3))
			if d := c.read(t); d.State != "published" || d.Attempts != 3 {
				t.Fatalf("the newest attempt: %+v", d)
			}
		})
	}
}

// A summary planned while the queue runs the older one's job is delivered by
// the same stream right after, with no pass in between.
func runSummaryHandoff(t *testing.T, fresh func(*testing.T) Fixture) {
	c := newSummaryCase(t, fresh(t), 1)
	reached, release := c.blockAt(2)
	defer release()
	planned := make(chan error, 1)
	go func() {
		<-reached
		e := c.v.envelope("handoff-newer", "handoff-newer-key", "newer state")
		_, err := c.x.Backend.ApplyVerification(c.v.ctx, c.v.command(store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}}))
		planned <- err
		release()
	}()
	handle := func(ctx context.Context, _ queue.VerificationPublicationArgs) error {
		return c.worker.Handle(ctx, c.queueJob(1))
	}
	runDeliveryQueue(t, c.x, map[string]bool{c.args.UniqueKey(): true}, handle, nil, func() bool {
		job := c.job(t)
		return job.State == logqueue.StateCompleted || job.State == logqueue.StateDiscarded
	})
	requireOK(t, awaitSummary(t, planned, "the newer summary's plan"))
	if d := c.read(t); d.Generation != 2 || d.State != "published" {
		t.Fatalf("after the stream ended: %+v", d)
	}
	if published := c.events(t, store.VerificationDeliveryPublishedEvent); len(published) != 1 {
		t.Fatalf("%d summaries published, want only the newer one", len(published))
	}
}

// A summary that the App has no access for states the workspace and the
// repository in its row, its page item, its event, its marker and the stopped
// task's next action. Another failure to get a credential keeps the fixed text
// of its class in all of them, and a published summary leaves neither.
func runSummaryAppAccess(t *testing.T, fresh func(*testing.T) Fixture) {
	c := newSummaryCase(t, fresh(t), 0)
	named := "workspace " + c.x.Workspace + " GitHub App is missing, revoked, suspended, or lacks access to repository " + summaryRepository + "; connect the GitHub App in workspace settings"
	const plain = "Workspace GitHub App access is unavailable."
	reader, owner := bootstrapOwner(t, c.x)
	metadata := func(label string) map[string]string {
		t.Helper()
		page, err := c.x.Backend.(store.VerificationReader).ReadVerificationPage(reader, store.VerificationAccess{TaskID: c.v.access.TaskID, UserID: owner.ID}, store.VerificationPageRequest{Kind: "publications", ContextID: c.v.contextID, Limit: 10})
		requireOK(t, err)
		source := c.read(t).SourcePublicationID
		for _, item := range page.Items {
			if item.ID == source {
				var meta map[string]string
				requireOK(t, json.Unmarshal(item.Metadata, &meta))
				return meta
			}
		}
		t.Fatalf("%s: the page lacks the summary", label)
		return nil
	}
	action := func() nextaction.NextAction {
		t.Helper()
		got, err := store.ReadNextAction(c.v.ctx, c.x.Backend, c.v.access.TaskID, store.NextActionOptions{Now: summaryStart(), Capabilities: map[core.Capability]bool{core.CapabilityRecoverWork: true}})
		requireOK(t, err)
		return got
	}
	round := func(label string, now time.Time, status int, permission bool, message string) {
		t.Helper()
		c.remote.set(func(r *summaryRemote) { r.access, r.refused, r.calls = status, 0, nil })
		for attempt := 1; attempt <= 5; attempt++ {
			if err := c.try(now, attempt); err == nil || strings.Contains(err.Error(), summaryProviderText) {
				t.Fatalf("%s: attempt %d returned %v", label, attempt, err)
			}
			state := "retrying"
			if attempt == 5 {
				state = "failed"
			}
			if d := c.read(t); d.State != state || d.CycleAttempts != attempt || d.ErrorClass != "auth" || d.AppPermission != permission || d.ErrorMessage != message {
				t.Fatalf("%s: after attempt %d: %+v", label, attempt, d)
			}
		}
		// GitHub refused the App in each attempt, and no attempt went further.
		if trace := c.remote.trace(); trace != "app app app app app" || c.remote.refused < 5 {
			t.Fatalf("%s: calls %q, refused %d", label, trace, c.remote.refused)
		}
		c.settle(t)
		if meta := metadata(label); meta["error_class"] != "auth" || meta["error_message"] != message || meta["delivery_state"] != "failed" {
			t.Fatalf("%s: page item %v", label, meta)
		}
		// alert also proves that the store's marker equals the fold of the whole
		// ledger.
		if got := c.alert(t); got == nil || got.VerificationDelivery == nil || got.Category != "auth" || got.Detail != message {
			t.Fatalf("%s: marker %s, want %q", label, verificationBytes(got), message)
		}
		failed := c.events(t, store.VerificationDeliveryFailedEvent)
		var payload map[string]any
		requireOK(t, json.Unmarshal(failed[len(failed)-1].Payload, &payload))
		wantMark, wantWorkspace := any(nil), any(nil)
		if permission {
			wantMark, wantWorkspace = true, c.x.Workspace
		}
		if payload["error_class"] != "auth" || payload["repository"] != summaryRepository || payload["app_permission"] != wantMark || payload["workspace_id"] != wantWorkspace {
			t.Fatalf("%s: event %s", label, failed[len(failed)-1].Payload)
		}
		got := action()
		if got.Details.VerificationDelivery == nil || got.Details.VerificationDelivery.ErrorClass != "auth" || got.Details.VerificationDelivery.ErrorMessage != message || !strings.Contains(got.Summary, message) ||
			!slices.ContainsFunc(got.Choices, func(choice nextaction.Choice) bool { return choice.ID == "retry_delivery" && choice.Allowed }) {
			t.Fatalf("%s: next action %s", label, verificationBytes(got))
		}
	}
	start := summaryStart()
	round("missing access", start, http.StatusForbidden, true, named)
	_, err := c.retry(c.person("usr-access"), "access-1")
	requireOK(t, err)
	c.requireNoAlert(t, "a retried summary")
	round("another auth failure", start.Add(time.Hour), http.StatusBadGateway, false, plain)
	_, err = c.retry(c.person("usr-access"), "access-2")
	requireOK(t, err)
	c.remote.set(func(r *summaryRemote) { r.access, r.calls = 0, nil })
	requireOK(t, c.try(start.Add(2*time.Hour), 1))
	if d := c.read(t); d.State != "published" || d.ErrorClass != "" || d.AppPermission || d.ErrorMessage != "" || c.remote.trace() != "app read write read" {
		t.Fatalf("with access: %+v after %q", d, c.remote.trace())
	}
	if meta := metadata("with access"); meta["error_message"] != "" || meta["delivery_state"] != "published" {
		t.Fatalf("with access: page item %v", meta)
	}
	c.requireNoAlert(t, "a published summary")
}

// SummarySeed is one task with delivered-to-be verification summaries, for the
// tests of packages that read or retry them through their own surface.
type SummarySeed struct {
	TaskID string
	cases  map[int]deliveryCase
	first  int
}

// NewSummarySeed creates a running task in the workspace of ctx, with evidence
// and one pending summary for each pull request number.
func NewSummarySeed(t *testing.T, st store.Backend, ctx context.Context, numbers ...int) *SummarySeed {
	t.Helper()
	workspace, ok := store.WorkspaceFromContext(ctx)
	if !ok || len(numbers) == 0 {
		t.Fatal("a summary seed needs a workspace and a pull request number")
	}
	x := Fixture{Backend: st, Context: ctx, Workspace: workspace}
	first := newDeliveryCase(t, x, summaryRepository, numbers[0])
	seed := &SummarySeed{TaskID: first.v.access.TaskID, cases: map[int]deliveryCase{numbers[0]: first}, first: numbers[0]}
	for _, number := range numbers[1:] {
		seed.cases[number] = addDeliveryCase(t, x, first.v, summaryRepository, number)
	}
	return seed
}

// Stop ends the pull request's round with an error of class and no retry time,
// and ends the round's queue job when settled is true.
func (s *SummarySeed) Stop(t *testing.T, number int, class string, settled bool) {
	t.Helper()
	c := s.cases[number]
	requireOK(t, c.x.Backend.RunVerificationDelivery(c.v.ctx, c.args, func(d *core.VerificationDelivery, save func(string, core.VerificationDelivery) error) error {
		if err := save("attempt", *d); err != nil {
			return err
		}
		next := *d
		next.ErrorClass, next.NextAttemptAt = class, nil
		return save("fail", next)
	}))
	if settled {
		c.settle(t)
	}
}

// Settle ends the pull request's unfinished queue job.
func (s *SummarySeed) Settle(t *testing.T, number int) {
	t.Helper()
	s.cases[number].settle(t)
}

// Publish delivers the pull request's pending summary.
func (s *SummarySeed) Publish(t *testing.T, number int) {
	t.Helper()
	c := s.cases[number]
	requireOK(t, c.x.Backend.RunVerificationDelivery(c.v.ctx, c.args, func(d *core.VerificationDelivery, save func(string, core.VerificationDelivery) error) error {
		if err := save("attempt", *d); err != nil {
			return err
		}
		next := *d
		next.ErrorClass, next.ObservedHead, next.ObservedDigest = "", d.TargetHead, d.TargetDigest
		return save("publish", next)
	}))
}

// Delivery is the pull request's newest summary.
func (s *SummarySeed) Delivery(t *testing.T, number int) core.VerificationDelivery {
	t.Helper()
	return s.cases[number].read(t)
}

// Job is the pull request's queue job.
func (s *SummarySeed) Job(t *testing.T, number int) logqueue.Job {
	t.Helper()
	return s.cases[number].job(t)
}

// Snapshot is everything a refused act must leave alone: every summary, every
// queue job's head and the task's ledger.
func (s *SummarySeed) Snapshot(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for _, number := range slices.Sorted(maps.Keys(s.cases)) {
		fmt.Fprintf(&out, "%s\n%d\n", verificationBytes(s.Delivery(t, number)), s.Job(t, number).Head)
	}
	c := s.cases[s.first]
	fmt.Fprintf(&out, "%s", verificationBytes(listEventsOK(t, c.x.Backend, c.v.ctx, s.TaskID)))
	return out.String()
}
