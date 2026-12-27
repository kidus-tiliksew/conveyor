package dispatch

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// publicationWorkerFixture keeps one delivery and saves as the stores do: each
// save is one short section that compares the row the worker last saw, and no
// lock is held while the callback runs.
type publicationWorkerFixture struct {
	store.Backend
	mu         sync.Mutex
	delivery   core.VerificationDelivery
	translated []string
	// saves lists each save the worker made, in order.
	saves []string
	// onSave runs after each accepted save, outside the section.
	onSave func(command string)
	rule   *store.VerificationDeliveryRule
	// ledger, when set, stores the task event of each save as the stores do:
	// with the context the run got, under an ID of its own.
	ledger store.Backend
}

func (b *publicationWorkerFixture) current() core.VerificationDelivery {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.delivery
}

func (b *publicationWorkerFixture) replace(change func(*core.VerificationDelivery)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(&b.delivery)
}

func (b *publicationWorkerFixture) RunVerificationDelivery(ctx context.Context, a queue.VerificationPublicationArgs, fn func(*core.VerificationDelivery, func(string, core.VerificationDelivery) error) error) error {
	ws, _ := store.WorkspaceFromContext(ctx)
	if !a.ValidWorkspace(ws) {
		return store.ErrVerificationAccess
	}
	seen := b.current()
	view := seen
	return fn(&view, func(command string, next core.VerificationDelivery) error {
		if err := func() error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if !store.VerificationDeliverySnapshotCurrent(seen, b.delivery) {
				return store.ErrVerificationConflict
			}
			b.saves = append(b.saves, command)
			if command == "check" {
				return nil
			}
			updated, event, err := store.SaveVerificationDelivery(seen, command, next, func() (store.VerificationDeliveryRule, error) {
				if b.rule != nil {
					return *b.rule, nil
				}
				return store.VerificationDeliveryRule{Policy: config.DefaultRecoveryPolicy(), TaskState: core.TaskRunning}, nil
			}, store.VerificationDeliveryNow(ctx))
			if err != nil {
				return err
			}
			if b.ledger != nil && event != nil {
				if err := b.ledger.AppendEvent(ctx, *event); err != nil {
					return err
				}
			}
			b.delivery, seen, view = updated, updated, updated
			return nil
		}(); err != nil {
			return err
		}
		if b.onSave != nil {
			b.onSave(command)
		}
		return nil
	})
}
func (b *publicationWorkerFixture) TranslateVerificationPublication(ctx context.Context, p store.VerificationPublication) error {
	ws, _ := store.WorkspaceFromContext(ctx)
	b.translated = append(b.translated, ws+":"+p.ID)
	return nil
}

func TestVerificationPublicationWorkerReconciliation(t *testing.T) {
	st := store.NewVolatileBackend()
	defer st.Close()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", GitHub: "org/repo"}}}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{42}, 32))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	credential := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "fixture", ClientID: "client"}, PrivateKey: private}
	if _, err = st.StoreWorkspaceGitHubApp(ctx, "demo", credential); err != nil {
		t.Fatal(err)
	}
	if _, err = st.RecordWorkspaceGitHubAppInstallation(ctx, "demo", 41, 12, "org"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/12":
			fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"}}`)
		case "/app/installations/12/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fixture-installation-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)})
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
		default:
			t.Errorf("unexpected App request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	for _, scenario := range []string{"success", "lost_response", "already_written", "readback_mismatch", "head_change", "head_mismatch", "auth_failure", "exhaustion"} {
		t.Run(scenario, func(t *testing.T) {
			summary := "### Durable verification\nallowlisted metadata"
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(summary)))
			b := &publicationWorkerFixture{Backend: st, delivery: core.VerificationDelivery{WorkspaceID: "demo", Repository: "org/repo", TaskID: "task", ContextID: "context", SourcePublicationID: "source", ID: "delivery", Generation: 1, State: "pending", PullRequestNumber: 42, TargetHead: strings.Repeat("a", 40), TargetDigest: digest, Summary: summary}}
			d := New(b, cfg, nil)
			d.GitHubApps = github.NewAppClient(server.Client(), server.URL)
			if scenario == "auth_failure" {
				d.WorkspaceGitHubApps = nil
			}
			worker := &verificationPublicationWorker{dispatcher: d}
			body := "agent Markdown\n<!-- conveyor:verification-evidence -->\nlegacy"
			if scenario == "already_written" {
				body = github.ComposeVerificationBody(body, "demo", "task", summary)
			}
			writes, reads := 0, 0
			d.ReadVerificationPR = func(context.Context, string, int) (github.VerificationPullRequest, error) {
				reads++
				pr := github.VerificationPullRequest{Number: 42, Body: body}
				pr.Head.SHA = strings.Repeat("a", 40)
				if scenario == "head_mismatch" || (scenario == "head_change" && reads > 1) {
					pr.Head.SHA = strings.Repeat("b", 40)
				}
				return pr, nil
			}
			d.WriteVerificationPR = func(_ context.Context, _ string, _ int, value string) error {
				writes++
				if !strings.Contains(value, "agent Markdown") || !strings.Contains(value, "legacy") {
					t.Fatal("body content erased")
				}
				if scenario != "readback_mismatch" && scenario != "exhaustion" {
					body = value
				}
				if scenario == "lost_response" {
					return errors.New("private response credentials")
				}
				return nil
			}
			args := queue.VerificationPublicationArgs{WorkspaceID: "demo", Repository: "org/repo", PullRequestNumber: 42}
			raw, _ := json.Marshal(args)
			job := queue.Job{WorkspaceID: "demo", ID: "opaque-stream", Args: raw, Attempt: 1, MaxAttempts: 5}
			calls := 1
			if scenario == "exhaustion" {
				calls = 5
			}
			for i := range calls {
				job.Attempt = i + 1
				err = worker.Work(ctx, job)
			}
			expected := "published"
			switch scenario {
			case "readback_mismatch", "auth_failure":
				expected = "retrying"
			case "head_change", "head_mismatch", "exhaustion":
				expected = "failed"
			}
			if b.delivery.State != expected {
				t.Fatalf("state=%s err=%v", b.delivery.State, err)
			}
			if expected == "published" && err != nil {
				t.Fatal(err)
			}
			if scenario == "already_written" && writes != 0 {
				t.Fatal("lost response caused another write")
			}
			if scenario == "lost_response" && (writes != 1 || reads != 2) {
				t.Fatal("lost response not reconciled")
			}
			if scenario == "head_mismatch" {
				if err != nil || writes != 0 || b.delivery.ErrorClass != "head_mismatch" || b.delivery.NextAttemptAt != nil {
					t.Fatalf("head mismatch delivery=%+v writes=%d err=%v", b.delivery, writes, err)
				}
			}
			if scenario == "head_change" {
				if err != nil || writes != 1 || b.delivery.ErrorClass != "head_mismatch" || b.delivery.NextAttemptAt != nil {
					t.Fatalf("changed head delivery=%+v writes=%d err=%v", b.delivery, writes, err)
				}
			}
			if strings.Contains(b.delivery.ErrorMessage, "private") {
				t.Fatal("provider error retained")
			}
			if expected == "published" {
				if err = worker.Work(ctx, job); err != nil {
					t.Fatal(err)
				}
				if writes > 1 {
					t.Fatal("published generation written twice")
				}
			}
		})
	}
}

func TestVerificationPublicationWorkerDiscarded(t *testing.T) {
	b := &publicationWorkerFixture{delivery: core.VerificationDelivery{WorkspaceID: "demo", Repository: "org/repo", TaskID: "task", ContextID: "context", SourcePublicationID: "source", ID: "delivery", Generation: 1, State: "pending", PullRequestNumber: 42}}
	worker := &verificationPublicationWorker{dispatcher: &Dispatcher{Store: b}}
	args := queue.VerificationPublicationArgs{WorkspaceID: "demo", Repository: "org/repo", PullRequestNumber: 42}
	raw, _ := json.Marshal(args)
	job := queue.Job{WorkspaceID: "demo", ID: "opaque-stream", Args: raw, Attempt: 5, MaxAttempts: 5}
	if err := worker.Discarded(t.Context(), job, "exhausted after private credentials"); err != nil {
		t.Fatal(err)
	}
	if b.delivery.State != "failed" || b.delivery.ErrorClass != "forge" || b.delivery.NextAttemptAt != nil {
		t.Fatalf("delivery=%+v", b.delivery)
	}
	if strings.Contains(b.delivery.ErrorMessage, "private") || strings.Contains(b.delivery.ErrorMessage, "exhausted") {
		t.Fatal("discard reason copied")
	}
}

func TestVerificationPublicationWorkspaceEnvelope(t *testing.T) {
	b := &publicationWorkerFixture{}
	w := &verificationPublicationWorker{dispatcher: &Dispatcher{Store: b}}
	p := store.VerificationPublication{ID: "same-source", TaskID: "same-task"}
	raw, _ := json.Marshal(p)
	for _, ws := range []string{"alpha", "beta"} {
		if err := w.Legacy(store.WithActor(t.Context(), store.SystemActor()), queue.Job{WorkspaceID: ws, ID: "same-stream", Args: raw}); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(b.translated, ",") != "alpha:same-source,beta:same-source" {
		t.Fatal("legacy identities crossed partitions")
	}
	for _, payload := range []string{string(raw), `{"ID":"same-source","TaskID":"same-task","workspace_id":"beta"}`, `{"ID":"same-source","TaskID":"same-task","WorkspaceID":"beta"}`} {
		ws := "alpha"
		if payload == string(raw) {
			ws = ""
		}
		if err := w.Legacy(store.WithActor(t.Context(), store.SystemActor()), queue.Job{WorkspaceID: ws, Args: []byte(payload)}); err == nil {
			t.Fatal("invalid legacy envelope accepted")
		}
	}
	for _, args := range []queue.VerificationPublicationArgs{{Repository: "org/repo", PullRequestNumber: 42}, {WorkspaceID: "beta", Repository: "org/repo", PullRequestNumber: 42}} {
		raw, _ := json.Marshal(args)
		if err := w.Work(store.WithActor(t.Context(), store.SystemActor()), queue.Job{WorkspaceID: "alpha", Args: raw}); err == nil {
			t.Fatal("typed workspace accepted")
		}
	}
	if len(b.translated) != 2 {
		t.Fatal("refused adapter accessed store")
	}
}

// component-verification-service: both producers must freeze the same trusted comparison before claim.
func TestVerificationDispatchReviewBinding(t *testing.T) {
	for _, scope := range []string{"", config.RefreshReviewDelta, config.RefreshReviewFull} {
		t.Run(scope, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewVolatileBackend()
			defer st.Close()
			task := core.Task{ID: core.NewTaskID(), Workspace: "demo", Repo: "repo", State: core.TaskQueued, NextStage: core.StageVerify, ReviewedHeadSHA: "head"}
			task.SetupContract.VerifyStage = true
			base, head := "base", "head"
			if scope != "" {
				task.ApprovalStale = true
				task.RefreshReviewScope = scope
				task.RefreshBaselineSHA = "approved"
				task.RefreshHeadSHA = "new"
				base, head = "approved", "new"
			}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"base_sha": "base", "head_sha": "head"})}); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "demo"}
			d := New(st, cfg, nil)
			route := config.StageRoute{Execution: config.ExecutionMCP, TimeoutText: "1h"}
			if err := d.createWorkOrder(ctx, cfg, task, route, ""); err != nil {
				t.Fatal(err)
			}
			orders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(orders) != 1 || orders[0].HeadSHA != head || orders[0].BaselineSHA != base || orders[0].ReviewScope != scope {
				t.Fatalf("verify binding: %+v", orders)
			}
			// Compare the review producer on an independent toggle-off control.
			// The end-to-end repository-local lifecycle scenario (component-verification-service) proves the sealed verify-to-review path.
			control := task
			control.ID = core.NewTaskID()
			control.NextStage = core.StageReview
			control.SetupContract.VerifyStage = false
			if err := st.CreateTask(ctx, control); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: control.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"base_sha": "base", "head_sha": "head"})}); err != nil {
				t.Fatal(err)
			}
			if err := d.createReviewRound(ctx, cfg, control, route); err != nil {
				t.Fatal(err)
			}
			orders, err = st.ListTaskWorkOrders(ctx, control.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, o := range orders {
				if o.Stage == core.StageReview {
					found = true
					if o.HeadSHA != head || o.BaselineSHA != base || o.ReviewScope != scope {
						t.Fatalf("review binding: %+v", o)
					}
				}
			}
			if !found {
				t.Fatal("review producer did not create an order")
			}
		})
	}
}

// summaryApps answers the worker's App lookup and runs before on each one.
type summaryApps struct {
	store.WorkspaceGitHubAppStore
	app    core.WorkspaceGitHubAppCredential
	before func()
}

func (a summaryApps) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	if a.before != nil {
		a.before()
	}
	return a.app, nil
}

// summaryWorker is the delivery worker over one pending delivery and a GitHub
// whose pull request body the test holds. trace lists every App lookup and
// every call, and hook runs inside each of them.
type summaryWorker struct {
	*verificationPublicationWorker
	fixture *publicationWorkerFixture
	ctx     context.Context
	now     time.Time
	mu      sync.Mutex
	body    string
	fail    bool
	trace   []string
	hook    func(step string)
}

func (w *summaryWorker) step(name string) {
	w.mu.Lock()
	w.trace = append(w.trace, name)
	hook := w.hook
	w.mu.Unlock()
	if hook != nil {
		hook(name)
	}
}

func newSummaryWorker(t *testing.T) *summaryWorker {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/12":
			fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"}}`)
		case "/app/installations/12/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fixture-installation-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)})
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
		default:
			t.Errorf("unexpected App request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	summary := "### Durable verification\nallowlisted metadata"
	fixture := &publicationWorkerFixture{delivery: core.VerificationDelivery{WorkspaceID: "demo", Repository: "org/repo", TaskID: "task", ContextID: "context", SourcePublicationID: "source", ID: "delivery", Generation: 1, State: "pending", PullRequestNumber: 42, TargetHead: strings.Repeat("a", 40), TargetDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(summary))), Summary: summary}}
	w := &summaryWorker{fixture: fixture, now: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC), body: "agent Markdown"}
	w.ctx = store.WithVerificationDeliveryClock(t.Context(), func() time.Time { return w.now })
	d := &Dispatcher{Store: fixture, GitHubApps: github.NewAppClient(server.Client(), server.URL)}
	d.WorkspaceGitHubApps = summaryApps{before: func() { w.step("app") }, app: core.WorkspaceGitHubAppCredential{
		WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: "demo", AppID: 41, AppSlug: "fixture", ClientID: "client", InstallationID: 12, InstallationAccount: "org"},
		PrivateKey:               string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	}}
	d.ReadVerificationPR = func(context.Context, string, int) (github.VerificationPullRequest, error) {
		w.step("read")
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.fail {
			return github.VerificationPullRequest{}, errors.New("private provider text")
		}
		pr := github.VerificationPullRequest{Number: 42, Body: w.body}
		pr.Head.SHA = strings.Repeat("a", 40)
		return pr, nil
	}
	d.WriteVerificationPR = func(_ context.Context, _ string, _ int, body string) error {
		w.step("write")
		w.mu.Lock()
		defer w.mu.Unlock()
		w.body = body
		return nil
	}
	w.verificationPublicationWorker = &verificationPublicationWorker{dispatcher: d}
	return w
}

// try runs the queue's given attempt of the delivery job.
func (w *summaryWorker) try(t *testing.T, attempt int) error {
	t.Helper()
	raw, err := json.Marshal(queue.VerificationPublicationArgs{WorkspaceID: "demo", Repository: "org/repo", PullRequestNumber: 42})
	if err != nil {
		t.Fatal(err)
	}
	return w.Work(w.ctx, queue.Job{WorkspaceID: "demo", ID: "summary-stream", Args: raw, Attempt: attempt, MaxAttempts: 5})
}

// The fifth failed attempt ends the round, and no earlier one does. The store
// then keeps the time of the automatic round only while the rule allows it.
func TestSummaryFive(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound int
		timed bool
	}{{"one round left", 2, true}, {"no round allowed", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSummaryWorker(t)
			w.fail = true
			w.fixture.rule = &store.VerificationDeliveryRule{Policy: config.RecoveryPolicy{AutomaticRecoveries: tc.bound, Window: time.Hour}, TaskState: core.TaskRunning}
			for attempt := 1; attempt <= 4; attempt++ {
				if err := w.try(t, attempt); err == nil {
					t.Fatalf("attempt %d reported success", attempt)
				}
				want := w.now.Add(time.Second << (attempt - 1))
				if d := w.fixture.current(); d.State != "retrying" || d.CycleAttempts != attempt || d.NextAttemptAt == nil || !d.NextAttemptAt.Equal(want) {
					t.Fatalf("after attempt %d: %+v", attempt, d)
				}
			}
			if err := w.try(t, 5); err == nil {
				t.Fatal("the fifth attempt reported success")
			}
			d := w.fixture.current()
			if d.State != "failed" || d.ErrorClass != "forge" || d.Attempts != 5 || strings.Contains(d.ErrorMessage, "private") {
				t.Fatalf("after the fifth attempt: %+v", d)
			}
			if tc.timed != (d.NextAttemptAt != nil) || tc.timed && !d.NextAttemptAt.Equal(w.now.Add(15*time.Minute)) {
				t.Fatalf("retry time after the fifth attempt: %v", d.NextAttemptAt)
			}
		})
	}
}

// A newer summary can take over a job that already used its tries. The queue's
// last try then waits instead of ending the job, until the summary had its own
// five tries.
func TestSummaryInherited(t *testing.T) {
	w := newSummaryWorker(t)
	w.fail = true
	for own := 1; own <= 4; own++ {
		err := w.try(t, 5)
		var snooze *queue.SnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != time.Second<<(own-1) {
			t.Fatalf("own attempt %d on the queue's last try returned %v, want a wait", own, err)
		}
		if d := w.fixture.current(); d.State != "retrying" || d.CycleAttempts != own {
			t.Fatalf("after own attempt %d: %+v", own, d)
		}
	}
	err := w.try(t, 5)
	var snooze *queue.SnoozeError
	if err == nil || errors.As(err, &snooze) {
		t.Fatalf("the fifth own attempt returned %v, want the job to end", err)
	}
	if d := w.fixture.current(); d.State != "failed" || d.CycleAttempts != 5 {
		t.Fatalf("after five own attempts: %+v", d)
	}
}

// The attempt is stored before the App lookup, and each of the four calls has
// its own check just before it.
func TestSummaryCalls(t *testing.T) {
	w := newSummaryWorker(t)
	var order []string
	w.fixture.onSave = func(command string) { order = append(order, command) }
	w.hook = func(step string) {
		if d := w.fixture.current(); d.State != "retrying" || d.Attempts != 1 {
			t.Errorf("%s saw %+v, want the stored attempt", step, d)
		}
		if !w.fixture.mu.TryLock() {
			t.Errorf("%s ran while the delivery was locked", step)
			return
		}
		w.fixture.mu.Unlock()
		order = append(order, step)
	}
	if err := w.try(t, 1); err != nil {
		t.Fatal(err)
	}
	want := "attempt check app check read check write check read publish"
	if got := strings.Join(order, " "); got != want {
		t.Fatalf("order\n got %s\nwant %s", got, want)
	}
	if d := w.fixture.current(); d.State != "published" {
		t.Fatalf("delivery=%+v", d)
	}
}

// A newer summary, or a newer attempt of the same summary, that appears before
// or during any call makes the older job stop: it makes no further call, saves
// nothing and ends normally, so the queue reads the newest summary next.
func TestSummaryFence(t *testing.T) {
	calls := []string{"app", "read", "write", "read"}
	replacements := map[string]func(*core.VerificationDelivery){
		"newer summary": func(d *core.VerificationDelivery) {
			d.ID, d.SourcePublicationID, d.Generation, d.State, d.Attempts, d.CycleAttempts = "newer", "newer-source", 2, "pending", 0, 0
		},
		"newer attempt": func(d *core.VerificationDelivery) { d.Attempts, d.CycleAttempts = 2, 2 },
	}
	for name, change := range replacements {
		for at := range calls {
			t.Run(fmt.Sprintf("%s during call %d %s", name, at+1, calls[at]), func(t *testing.T) {
				w := newSummaryWorker(t)
				made := 0
				w.hook = func(string) {
					if made++; made == at+1 {
						w.fixture.replace(change)
					}
				}
				if err := w.try(t, 1); err != nil {
					t.Fatalf("the replaced job returned %v, want a normal end", err)
				}
				if got := strings.Join(w.trace, " "); got != strings.Join(calls[:at+1], " ") {
					t.Fatalf("calls after the replacement: %s", got)
				}
				want := core.VerificationDelivery{State: "retrying", Attempts: 1, CycleAttempts: 1, Generation: 1}
				change(&want)
				if d := w.fixture.current(); d.State != want.State || d.Attempts != want.Attempts || d.Generation != want.Generation || d.ErrorClass != "" {
					t.Fatalf("the replaced job changed the row: %+v", d)
				}
			})
		}
	}
	control := newSummaryWorker(t)
	if err := control.try(t, 1); err != nil {
		t.Fatal(err)
	}
	if d := control.fixture.current(); d.State != "published" || !strings.Contains(control.body, "Durable verification") || strings.Join(control.trace, " ") != strings.Join(calls, " ") {
		t.Fatalf("the unreplaced job did not publish: %+v calls %v", d, control.trace)
	}
}

// TestVerificationAppAccess reads the stored summary after each attempt of the
// real worker. Missing App access keeps the auth class and names the workspace
// and the repository of the row, another failure to get a credential keeps the
// fixed text of the class, and success leaves neither.
func TestVerificationAppAccess(t *testing.T) {
	const slug, plain = "fixture/summary", "Workspace GitHub App access is unavailable."
	named := appAccessText("acme-space", slug)
	st := store.NewVolatileBackend()
	defer st.Close()
	repo := config.Repo{Name: "alias", GitHub: slug}
	g, d, ctx := newAppAccess(t, st, "acme-space", repo)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "acme-space", Repos: []config.Repo{repo}}); err != nil {
		t.Fatal(err)
	}
	seed := storetest.NewSummarySeed(t, st, ctx, 7001)
	body, reads, writes := "agent Markdown", 0, 0
	d.ReadVerificationPR = func(context.Context, string, int) (github.VerificationPullRequest, error) {
		reads++
		pr := github.VerificationPullRequest{Number: 7001, Body: body}
		pr.Head.SHA = strings.Repeat("a", 40)
		return pr, nil
	}
	d.WriteVerificationPR = func(_ context.Context, _ string, _ int, next string) error {
		writes++
		body = next
		return nil
	}
	worker := &verificationPublicationWorker{dispatcher: d}
	args, err := json.Marshal(queue.VerificationPublicationArgs{WorkspaceID: "acme-space", Repository: slug, PullRequestNumber: 7001})
	if err != nil {
		t.Fatal(err)
	}
	lost := func() { g.lost[appAccessList] = true }
	for i, step := range []struct {
		name       string
		deny       func()
		requests   []string
		permission bool
		message    string
	}{
		{"no App", func() { g.connected = false }, nil, true, named},
		{"network", lost, []string{appAccessMint, appAccessList}, false, plain},
		{"an uncovered repository", func() { g.covered = []string{"fixture/other"} }, []string{appAccessList}, true, named},
		{"network again", lost, []string{appAccessList}, false, plain},
	} {
		g.connected, g.covered = true, []string{slug}
		clear(g.lost)
		step.deny()
		err := worker.Work(ctx, queue.Job{WorkspaceID: "acme-space", ID: "summary", Args: args, Attempt: i + 1, MaxAttempts: 5})
		if err == nil || err.Error() != "verification publication auth" {
			t.Fatalf("%s: err=%v", step.name, err)
		}
		if got := g.take(); !slices.Equal(got, step.requests) || reads != 0 || writes != 0 {
			t.Fatalf("%s: requests %q reads=%d writes=%d", step.name, got, reads, writes)
		}
		row := seed.Delivery(t, 7001)
		if row.State != "retrying" || row.Attempts != i+1 || row.ErrorClass != "auth" || row.AppPermission != step.permission || row.ErrorMessage != step.message {
			t.Fatalf("%s: %+v", step.name, row)
		}
		requireNoAppAccessSecret(t, fmt.Sprintf("%+v", row))
	}
	g.connected, g.covered = true, []string{slug}
	clear(g.lost)
	if err := worker.Work(ctx, queue.Job{WorkspaceID: "acme-space", ID: "summary", Args: args, Attempt: 5, MaxAttempts: 5}); err != nil {
		t.Fatal(err)
	}
	if row := seed.Delivery(t, 7001); row.State != "published" || row.ErrorClass != "" || row.AppPermission || row.ErrorMessage != "" || reads != 2 || writes != 1 {
		t.Fatalf("with access: %+v reads=%d writes=%d", row, reads, writes)
	}
}

// stopLedger is a real store with running tasks, and the router that reads it
// and records every email it would send.
type stopLedger struct {
	store.Backend
	ctx  context.Context
	jobs *jobRecorder
}

func newStopLedger(t *testing.T, workspace string, tasks ...string) (*stopLedger, *notifications.Router) {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	l := &stopLedger{Backend: st, ctx: store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), workspace), jobs: &jobRecorder{}}
	for _, id := range tasks {
		l.running(t, st, id)
	}
	router := notificationService(st, &notifyStore{}, l.jobs)
	router.Store = anyWorkspaceRouting{&notifyStore{}}
	return l, router
}

// anyWorkspaceRouting has the one operator of notifyStore in every workspace,
// because the delivery worker's fixture works in one of its own.
type anyWorkspaceRouting struct{ *notifyStore }

func (r anyWorkspaceRouting) ListNotificationRecipients(ctx context.Context, _ string) ([]store.NotificationRecipient, error) {
	return r.notifyStore.ListNotificationRecipients(ctx, "test")
}

func (l *stopLedger) running(t *testing.T, st store.Store, id string) {
	t.Helper()
	workspace, _ := store.WorkspaceFromContext(l.ctx)
	if err := st.CreateTask(l.ctx, core.Task{ID: id, Workspace: workspace, Repo: "app", Title: "Title " + id, State: core.TaskRunning, NextStage: core.StageVerify, PolicyVersion: 1, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

// failures returns the task's stored summary failures, oldest first.
func (l *stopLedger) failures(t *testing.T, task string) []core.Event {
	t.Helper()
	events, err := l.ListEvents(l.ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	var out []core.Event
	for _, event := range events {
		if event.Kind == store.VerificationDeliveryFailedEvent {
			out = append(out, event)
		}
	}
	return out
}

// requireStopEmails requires exactly one email for each of the stops, in order.
func (l *stopLedger) requireStopEmails(t *testing.T, label, task string, stops ...core.Event) {
	t.Helper()
	jobs := l.jobs.forTask(task)
	if len(jobs) != len(stops) {
		t.Fatalf("%s: %d emails for %s, want %d", label, len(jobs), task, len(stops))
	}
	for i, stop := range stops {
		if want := fmt.Sprintf(":task:%s:forge_failure:event-%d:op", task, stop.ID); jobs[i].kind != (queue.EmailSendArgs{}).Kind() || !strings.HasSuffix(jobs[i].key, want) {
			t.Fatalf("%s: email %d is %s %s, want %s", label, i, jobs[i].kind, jobs[i].key, want)
		}
	}
}

// committingPass is a delivery pass over two pull requests. Its first run
// commits the stop of one task's summary and a failure with a planned round of
// another task, and finds the second pull request locked. Its next run finds
// nothing left to do.
type committingPass struct {
	stops, waits string
	runs         int
	append       func(context.Context, core.Event) error
}

func (p *committingPass) run(ctx context.Context) error {
	p.runs++
	if p.runs > 1 {
		return nil
	}
	for _, row := range []struct {
		task string
		more map[string]any
	}{{p.waits, map[string]any{"next_attempt_at": time.Now().Add(time.Hour)}}, {p.stops, nil}} {
		payload := map[string]any{"pr_key": "org/repo#" + row.task, "generation": 1, "error_class": "forge"}
		for key, value := range row.more {
			payload[key] = value
		}
		if err := p.append(ctx, core.Event{TaskID: row.task, Kind: store.VerificationDeliveryFailedEvent, Payload: core.JSONPayload(payload)}); err != nil {
			return err
		}
	}
	return store.ErrVerificationDeliveryBusy
}

// clockPassStore runs committingPass as its delivery pass.
type clockPassStore struct {
	*stopLedger
	pass *committingPass
}

func (s *clockPassStore) ReconcileVerificationDeliveries(ctx context.Context) error {
	return s.pass.run(ctx)
}

// The delivery job commits a stop and then reports its own error, and the stop
// still sends one notice. A round with another one planned sends none, and a
// stop after a retry is a new one.
func TestSummaryStopNotice(t *testing.T) {
	w := newSummaryWorker(t)
	w.fail = true
	ledger, router := newStopLedger(t, "demo", "task")
	w.fixture.ledger = ledger.Backend
	w.dispatcher.Notifications = router
	round := func(automatic int) error {
		t.Helper()
		w.fixture.rule = &store.VerificationDeliveryRule{Policy: config.RecoveryPolicy{AutomaticRecoveries: automatic, Window: time.Hour}, TaskState: core.TaskRunning}
		for attempt := 1; attempt <= 4; attempt++ {
			if err := w.try(t, attempt); err == nil {
				t.Fatalf("attempt %d reported success", attempt)
			}
		}
		return w.try(t, 5)
	}
	// retry starts a new round a minute after the last one ended.
	retry := func() {
		t.Helper()
		w.now = w.now.Add(time.Minute)
		if err := ledger.AppendEvent(ledger.ctx, core.Event{TaskID: "task", At: w.now, Kind: store.VerificationDeliveryRetryEvent, Payload: core.JSONPayload(map[string]any{"pr_key": store.VerificationDeliveryKey("org/repo", 42), "generation": 1})}); err != nil {
			t.Fatal(err)
		}
		w.now = w.now.Add(time.Minute)
		w.fixture.replace(func(d *core.VerificationDelivery) { d.State, d.CycleAttempts, d.NextAttemptAt = "pending", 0, nil })
	}

	if err := round(2); err == nil || w.fixture.current().NextAttemptAt == nil {
		t.Fatalf("the first round returned %v and left %+v, want a planned round", err, w.fixture.current())
	}
	if failed := ledger.failures(t, "task"); len(failed) != 1 {
		t.Fatalf("stored failures after the first round: %d, want 1", len(failed))
	}
	ledger.requireStopEmails(t, "a round with another one planned", "task")

	retry()
	err := round(0)
	failed := ledger.failures(t, "task")
	if err == nil || err.Error() != "verification publication forge" || w.fixture.current().State != "failed" || w.fixture.current().NextAttemptAt != nil || len(failed) != 2 {
		t.Fatalf("the last round returned %v and left %+v with %d failures, want a stop", err, w.fixture.current(), len(failed))
	}
	ledger.requireStopEmails(t, "the stop", "task", failed[1])
	if err := w.try(t, 5); err != nil {
		t.Fatalf("a job after the stop: %v", err)
	}
	ledger.requireStopEmails(t, "a job after the stop", "task", failed[1])

	retry()
	ledger.requireStopEmails(t, "the retry", "task", failed[1])
	if err := round(0); err == nil {
		t.Fatal("the round after the retry reported success")
	}
	failed = ledger.failures(t, "task")
	if len(failed) != 3 {
		t.Fatalf("stored failures after the retry: %d, want 3", len(failed))
	}
	ledger.requireStopEmails(t, "a later stop", "task", failed[1], failed[2])
}

// A delivery job that the queue gave up stops its summary, and that stop sends
// one notice. A second discard of the same job changes and sends nothing.
func TestDiscardStopNotice(t *testing.T) {
	ledger, router := newStopLedger(t, "demo", "task")
	b := &publicationWorkerFixture{ledger: ledger.Backend, delivery: core.VerificationDelivery{WorkspaceID: "demo", Repository: "org/repo", TaskID: "task", ContextID: "context", SourcePublicationID: "source", ID: "delivery", Generation: 1, State: "pending", PullRequestNumber: 42}}
	worker := &verificationPublicationWorker{dispatcher: &Dispatcher{Store: b, Notifications: router}}
	raw, err := json.Marshal(queue.VerificationPublicationArgs{WorkspaceID: "demo", Repository: "org/repo", PullRequestNumber: 42})
	if err != nil {
		t.Fatal(err)
	}
	job := queue.Job{WorkspaceID: "demo", ID: "opaque-stream", Args: raw, Attempt: 5, MaxAttempts: 5}
	for _, label := range []string{"the discard", "a second discard"} {
		if err := worker.Discarded(t.Context(), job, "exhausted"); err != nil {
			t.Fatal(err)
		}
		failed := ledger.failures(t, "task")
		if len(failed) != 1 || b.current().State != "failed" {
			t.Fatalf("%s left %d stored failures and %+v, want one stop", label, len(failed), b.current())
		}
		ledger.requireStopEmails(t, label, "task", failed[0])
	}
}

// The order clock's delivery pass can stop one summary and find another pull
// request locked. The clock returns the busy error, so the queue runs it again,
// and the committed stop has sent its one notice.
func TestClockStopNotice(t *testing.T) {
	ledger, router := newStopLedger(t, "test", "stops", "waits")
	st := &clockPassStore{stopLedger: ledger, pass: &committingPass{stops: "stops", waits: "waits", append: ledger.AppendEvent}}
	d := New(st, &config.Config{Workspace: "test"}, nil)
	d.Notifications = router
	clock := &orderClockWorker{dispatcher: d}
	if err := clock.Work(t.Context(), testJob(queue.OrderClockArgs{WorkspaceID: "test"}, 1, 1, 5)); !errors.Is(err, store.ErrVerificationDeliveryBusy) {
		t.Fatalf("the clock returned %v, want the busy error", err)
	}
	stops, waits := ledger.failures(t, "stops"), ledger.failures(t, "waits")
	if len(stops) != 1 || len(waits) != 1 {
		t.Fatalf("the pass stored %d and %d failures, want one each", len(stops), len(waits))
	}
	ledger.requireStopEmails(t, "the first pass", "stops", stops[0])
	ledger.requireStopEmails(t, "a failure with a planned round", "waits")
	if err := clock.Work(t.Context(), testJob(queue.OrderClockArgs{WorkspaceID: "test"}, 1, 2, 5)); err != nil || st.pass.runs != 2 {
		t.Fatalf("the clock's second run: err=%v passes=%d", err, st.pass.runs)
	}
	ledger.requireStopEmails(t, "the second pass", "stops", stops[0])
}
