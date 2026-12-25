package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedCall struct {
	kind, repository, sha, ref string
	branches                   []string
	pr                         PullRequest
	issue                      Issue
}

type recordingHandlers struct {
	mu    sync.Mutex
	calls []recordedCall
	err   []error
}

func (r *recordingHandlers) next() error {
	if len(r.err) == 0 {
		return nil
	}
	err := r.err[0]
	r.err = r.err[1:]
	return err
}

func (r *recordingHandlers) handlers() WebhookHandlers {
	return WebhookHandlers{
		PullRequest: func(_ context.Context, repository string, pr PullRequest) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, recordedCall{kind: "pull_request", repository: repository, pr: pr})
			return r.next()
		},
		Checks: func(_ context.Context, repository, sha string, branches []string) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, recordedCall{kind: "checks", repository: repository, sha: sha, branches: branches})
			return r.next()
		},
		Push: func(_ context.Context, repository, ref string) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, recordedCall{kind: "push", repository: repository, ref: ref})
			return r.next()
		},
		ReadyIssue: func(_ context.Context, repository string, issue Issue) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, recordedCall{kind: "issue", repository: repository, issue: issue})
			return r.next()
		},
		DeploymentStatus: func(_ context.Context, repository string, status DeploymentStatus) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, recordedCall{kind: "deployment_status", repository: repository, sha: status.Commit})
			return r.next()
		},
	}
}

// TestParseWebhookMapsEachEvent: each subscribed event and action maps to
// its handler with the payload's repository, pull request, commit, branches,
// ref, or issue, and every other event or action applies nothing
// (feature-quiet-idle-runtime, GitHub webhook receiver; component-runtime,
// GitHub webhook applier; req-quiet-idle-runtime AC-3.1).
func TestParseWebhookMapsEachEvent(t *testing.T) {
	const repo = `"repository":{"full_name":"acme/app"}`
	merged := `{"action":"closed","number":41,"pull_request":{"number":41,"html_url":"https://github.com/acme/app/pull/41","state":"closed","merged":true,"merge_commit_sha":"landed","merged_by":{"login":"octocat"},"head":{"sha":"head-sha","ref":"conveyor/task-1"},"base":{"sha":"base-sha"}},` + repo + `}`
	cases := []struct {
		name, event, body string
		want              *recordedCall
	}{
		{"merged pull request", "pull_request", merged, &recordedCall{kind: "pull_request", repository: "acme/app", pr: PullRequest{Number: 41, URL: "https://github.com/acme/app/pull/41", State: "closed", Merged: true, MergeCommitSHA: "landed", MergedBy: "octocat", HeadSHA: "head-sha", HeadRef: "conveyor/task-1", BaseSHA: "base-sha", Mergeable: "UNKNOWN"}}},
		{"synchronized pull request", "pull_request", `{"action":"synchronize","pull_request":{"number":41,"state":"open","head":{"sha":"new","ref":"conveyor/task-1"}},` + repo + `}`, &recordedCall{kind: "pull_request", repository: "acme/app", pr: PullRequest{Number: 41, State: "open", HeadSHA: "new", HeadRef: "conveyor/task-1", Mergeable: "UNKNOWN"}}},
		{"form-encoded pull request", "pull_request", "payload=" + url.QueryEscape(merged), &recordedCall{kind: "pull_request", repository: "acme/app", pr: PullRequest{Number: 41, URL: "https://github.com/acme/app/pull/41", State: "closed", Merged: true, MergeCommitSHA: "landed", MergedBy: "octocat", HeadSHA: "head-sha", HeadRef: "conveyor/task-1", BaseSHA: "base-sha", Mergeable: "UNKNOWN"}}},
		{"completed check suite", "check_suite", `{"action":"completed","check_suite":{"head_sha":"head-sha","head_branch":"conveyor/task-1","pull_requests":[{"head":{"ref":"conveyor/task-1"}}]},` + repo + `}`, &recordedCall{kind: "checks", repository: "acme/app", sha: "head-sha", branches: []string{"conveyor/task-1"}}},
		{"requested check suite", "check_suite", `{"action":"requested","check_suite":{"head_sha":"head-sha"},` + repo + `}`, nil},
		{"completed check run", "check_run", `{"action":"completed","check_run":{"head_sha":"run-sha","check_suite":{"head_branch":""},"pull_requests":[{"head":{"ref":"conveyor/task-2"}}]},` + repo + `}`, &recordedCall{kind: "checks", repository: "acme/app", sha: "run-sha", branches: []string{"conveyor/task-2"}}},
		{"created check run", "check_run", `{"action":"created","check_run":{"head_sha":"run-sha"},` + repo + `}`, nil},
		{"status", "status", `{"sha":"status-sha","state":"success","branches":[{"name":"conveyor/task-3"},{"name":"main"}],` + repo + `}`, &recordedCall{kind: "checks", repository: "acme/app", sha: "status-sha", branches: []string{"conveyor/task-3", "main"}}},
		{"push to a branch", "push", `{"ref":"refs/heads/main",` + repo + `}`, &recordedCall{kind: "push", repository: "acme/app", ref: "refs/heads/main"}},
		{"push of a tag", "push", `{"ref":"refs/tags/v1",` + repo + `}`, nil},
		{"branch deletion", "push", `{"ref":"refs/heads/old","deleted":true,` + repo + `}`, nil},
		{"ready label", "issues", `{"action":"labeled","label":{"name":"conveyor:ready"},"issue":{"number":7,"title":"Fix it","body":"Details","html_url":"https://github.com/acme/app/issues/7","state":"open"},` + repo + `}`, &recordedCall{kind: "issue", repository: "acme/app", issue: Issue{Number: 7, Title: "Fix it", Body: "Details", URL: "https://github.com/acme/app/issues/7"}}},
		{"other label", "issues", `{"action":"labeled","label":{"name":"bug"},"issue":{"number":7,"state":"open"},` + repo + `}`, nil},
		{"ready label on a pull request", "issues", `{"action":"labeled","label":{"name":"conveyor:ready"},"issue":{"number":8,"state":"open","pull_request":{"url":"x"}},` + repo + `}`, nil},
		{"ready label on a closed issue", "issues", `{"action":"labeled","label":{"name":"conveyor:ready"},"issue":{"number":9,"state":"closed"},` + repo + `}`, nil},
		{"opened issue", "issues", `{"action":"opened","issue":{"number":7,"state":"open"},` + repo + `}`, nil},
		{"ping", "ping", `{"zen":"Keep it logically awesome."}`, nil},
		{"installation", "installation", `{"action":"created"}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, err := parseWebhook(tc.event, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if action != nil {
					t.Fatal("event mapped to an action")
				}
				return
			}
			if action == nil {
				t.Fatal("event mapped to nothing")
			}
			recorder := &recordingHandlers{}
			if err := action(context.Background(), recorder.handlers()); err != nil {
				t.Fatal(err)
			}
			if len(recorder.calls) != 1 || !reflect.DeepEqual(recorder.calls[0], *tc.want) {
				t.Fatalf("calls=%+v, want %+v", recorder.calls, *tc.want)
			}
		})
	}
	if _, err := parseWebhook("pull_request", []byte("{not json")); !errors.Is(err, errMalformedDelivery) {
		t.Fatalf("malformed payload: %v", err)
	}
}

// TestParseWebhookDeploymentStatus: a deployment_status delivery of any state
// maps to the deployment handler with the repository, the status's state,
// the status's environment name or else the deployment's, the deployment's
// commit in lower case, and the status's creation time. A delivery without
// one of them is malformed, never an empty report (feature-production-
// feedback-live FB-4; component-production-feedback invariants 10 and 11).
func TestParseWebhookDeploymentStatus(t *testing.T) {
	const commit = "5F3C2AB5F3C2AB5F3C2AB5F3C2AB5F3C2AB5F3C2"
	created := time.Date(2026, 11, 26, 9, 30, 0, 0, time.UTC)
	body := func(status, deployment string) string {
		return `{"action":"created","deployment_status":{` + status + `},"deployment":{` + deployment + `},"repository":{"full_name":"acme/app"}}`
	}
	if !strings.Contains(strings.Join(WebhookEvents, ","), "deployment_status") {
		t.Fatalf("WebhookEvents=%v, want deployment_status", WebhookEvents)
	}
	for _, tc := range []struct {
		name, body string
		want       DeploymentStatus
	}{
		{"success", body(`"state":"success","environment":"Production","created_at":"2026-11-26T09:30:00Z","updated_at":"2026-11-26T10:00:00Z"`, `"sha":"`+commit+`","environment":"production","created_at":"2026-11-26T09:00:00Z"`), DeploymentStatus{State: "success", Environment: "Production", Commit: strings.ToLower(commit), ReportedAt: created}},
		{"failure", body(`"state":"failure","environment":"staging","created_at":"2026-11-26T09:30:00Z"`, `"sha":"`+commit+`"`), DeploymentStatus{State: "failure", Environment: "staging", Commit: strings.ToLower(commit), ReportedAt: created}},
		{"deployment environment stands in", body(`"state":"in_progress","created_at":"2026-11-26T09:30:00Z"`, `"sha":"`+commit+`","environment":"preview"`), DeploymentStatus{State: "in_progress", Environment: "preview", Commit: strings.ToLower(commit), ReportedAt: created}},
		{"form-encoded", "payload=" + url.QueryEscape(body(`"state":"success","environment":"prod","created_at":"2026-11-26T09:30:00Z"`, `"sha":"`+commit+`"`)), DeploymentStatus{State: "success", Environment: "prod", Commit: strings.ToLower(commit), ReportedAt: created}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, err := parseWebhook("deployment_status", []byte(tc.body))
			if err != nil || action == nil {
				t.Fatalf("action=%v err=%v", action != nil, err)
			}
			var gotRepository string
			var got DeploymentStatus
			if err := action(context.Background(), WebhookHandlers{DeploymentStatus: func(_ context.Context, repository string, status DeploymentStatus) error {
				gotRepository, got = repository, status
				return nil
			}}); err != nil {
				t.Fatal(err)
			}
			if gotRepository != "acme/app" || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("repository=%q status=%+v, want acme/app %+v", gotRepository, got, tc.want)
			}
			// A nil handler skips the event.
			if err := action(context.Background(), WebhookHandlers{}); err != nil {
				t.Fatal(err)
			}
		})
	}
	for name, malformed := range map[string]string{
		"no state":          body(`"environment":"prod","created_at":"2026-11-26T09:30:00Z"`, `"sha":"`+commit+`"`),
		"no environment":    body(`"state":"success","created_at":"2026-11-26T09:30:00Z"`, `"sha":"`+commit+`"`),
		"short commit":      body(`"state":"success","environment":"prod","created_at":"2026-11-26T09:30:00Z"`, `"sha":"5f3c2ab"`),
		"no commit":         body(`"state":"success","environment":"prod","created_at":"2026-11-26T09:30:00Z"`, ``),
		"no creation time":  body(`"state":"success","environment":"prod"`, `"sha":"`+commit+`"`),
		"bad creation time": body(`"state":"success","environment":"prod","created_at":"yesterday"`, `"sha":"`+commit+`"`),
		"no repository":     `{"deployment_status":{"state":"success","environment":"prod","created_at":"2026-11-26T09:30:00Z"},"deployment":{"sha":"` + commit + `"}}`,
		"not json":          "{not json",
		"secret not json":   `{"deployment_status":{"state":"` + syntheticSecret + `"`,
		"secret wrong type": body(`"state":{"value":"`+syntheticSecret+`"},"environment":"prod","created_at":"2026-11-26T09:30:00Z"`, `"sha":"`+commit+`"`),
	} {
		_, err := parseWebhook("deployment_status", []byte(malformed))
		if !errors.Is(err, errMalformedDelivery) {
			t.Errorf("%s: err=%v, want a malformed delivery", name, err)
			continue
		}
		if strings.Contains(err.Error(), "yesterday") || strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), "not json") {
			t.Errorf("%s: err=%q echoes a payload value", name, err)
		}
	}
	// An invalid creation time names the field and never its value, which
	// Go's decoder and time parser errors would quote.
	for name, malformed := range map[string]string{
		"credential-shaped":      body(`"state":"success","environment":"prod","created_at":"`+syntheticSecret+`"`, `"sha":"`+commit+`"`),
		"form credential-shaped": "payload=" + url.QueryEscape(body(`"state":"success","environment":"prod","created_at":"`+syntheticSecret+`"`, `"sha":"`+commit+`"`)),
		"number":                 body(`"state":"success","environment":"prod","created_at":1795680000`, `"sha":"`+commit+`"`),
	} {
		_, err := parseWebhook("deployment_status", []byte(malformed))
		if !errors.Is(err, errMalformedDelivery) || !strings.Contains(err.Error(), "deployment_status.created_at") || strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), "1795680000") {
			t.Errorf("%s: err=%v, want a malformed delivery naming deployment_status.created_at without its value", name, err)
		}
	}
}

// syntheticSecret has the shape of a GitHub personal access token. It is
// not a credential.
var syntheticSecret = "ghp_" + strings.Repeat("Z9y8X7w6", 5)[:36]

// TestWebhookApplierDeploymentStatusLogOmitsFieldValues: a deployment_status
// delivery whose created_at holds a credential-shaped value writes one error
// line that names the field and not the value, is neither retried nor
// forgotten, and calls no handler (component-identity-membership invariants
// 45 and 46).
func TestWebhookApplierDeploymentStatusLogOmitsFieldValues(t *testing.T) {
	const commit = "5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2"
	for name, body := range map[string]string{
		"JSON":         `{"deployment_status":{"state":"success","environment":"prod","created_at":"` + syntheticSecret + `"},"deployment":{"sha":"` + commit + `"},"repository":{"full_name":"acme/app"}}`,
		"form-encoded": "payload=" + url.QueryEscape(`{"deployment_status":{"state":"success","environment":"prod","created_at":"`+syntheticSecret+`"},"deployment":{"sha":"`+commit+`"},"repository":{"full_name":"acme/app"}}`),
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplierFixture(nil)
			f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: "deploy-bad-time", Event: "deployment_status", Body: []byte(body)})
			f.applier.Wait()
			if len(f.recorder.calls) != 0 || len(f.sleeps) != 0 || len(f.forgotten) != 0 || len(f.lines) != 1 {
				t.Fatalf("calls=%v sleeps=%v forgotten=%v lines=%v", f.recorder.calls, f.sleeps, f.forgotten, f.lines)
			}
			line := f.lines[0]
			if !strings.Contains(line, `level=error msg="GitHub webhook delivery not applied" workspace=demo delivery=deploy-bad-time event=deployment_status`) || !strings.Contains(line, "deployment_status.created_at") || !strings.Contains(line, errMalformedDelivery.Error()) {
				t.Fatalf("line=%q, want the malformed outcome naming deployment_status.created_at", line)
			}
			if strings.Contains(line, syntheticSecret) || strings.Contains(line, "ghp_") || strings.Contains(line, "Z9y8X7w6") {
				t.Fatalf("line=%q echoes the created_at value", line)
			}
		})
	}
}

type applierFixture struct {
	applier   *WebhookApplier
	recorder  *recordingHandlers
	mu        sync.Mutex
	lines     []string
	sleeps    []time.Duration
	forgotten []string
	delivered []string
	bound     []string
}

func newApplierFixture(forgetErr error) *applierFixture {
	f := &applierFixture{recorder: &recordingHandlers{}}
	f.applier = &WebhookApplier{
		Handlers: f.recorder.handlers(),
		Bind: func(ctx context.Context, workspace string) context.Context {
			f.mu.Lock()
			f.bound = append(f.bound, workspace)
			f.mu.Unlock()
			return ctx
		},
		Forget: func(_ context.Context, workspace, delivery string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.forgotten = append(f.forgotten, workspace+"/"+delivery)
			return forgetErr
		},
		Delivered: func(workspace string) {
			f.mu.Lock()
			f.delivered = append(f.delivered, workspace)
			f.mu.Unlock()
		},
		Logf: func(format string, args ...any) {
			f.mu.Lock()
			f.lines = append(f.lines, fmt.Sprintf(format, args...))
			f.mu.Unlock()
		},
		Sleep: func(_ context.Context, d time.Duration) error {
			f.mu.Lock()
			f.sleeps = append(f.sleeps, d)
			f.mu.Unlock()
			return nil
		},
	}
	f.applier.Start(context.Background())
	return f
}

var pushDelivery = WebhookDelivery{Workspace: "demo", ID: "delivery-7", Event: "push", Body: []byte(`{"ref":"refs/heads/main","repository":{"full_name":"acme/app"}}`)}

// TestWebhookApplierRetriesThenForgetsFailedDelivery: an application that
// keeps failing is retried after one and then two seconds, then writes one
// error-level line naming the workspace, delivery, and event and forgets the
// delivery, so GitHub's redelivery applies it again; nothing is lost
// silently (component-runtime, GitHub webhook applier).
func TestWebhookApplierRetriesThenForgetsFailedDelivery(t *testing.T) {
	f := newApplierFixture(nil)
	failure := errors.New("database unavailable")
	f.recorder.err = []error{failure, failure, failure}
	f.applier.Submit(pushDelivery)
	f.applier.Wait()
	if len(f.recorder.calls) != 3 || !reflect.DeepEqual(f.sleeps, []time.Duration{time.Second, 2 * time.Second}) {
		t.Fatalf("calls=%d sleeps=%v", len(f.recorder.calls), f.sleeps)
	}
	if len(f.lines) != 1 || !strings.Contains(f.lines[0], `level=error msg="GitHub webhook delivery not applied" workspace=demo delivery=delivery-7 event=push`) || !strings.Contains(f.lines[0], "database unavailable") {
		t.Fatalf("lines=%v", f.lines)
	}
	if !reflect.DeepEqual(f.forgotten, []string{"demo/delivery-7"}) || !reflect.DeepEqual(f.delivered, []string{"demo"}) || !reflect.DeepEqual(f.bound, []string{"demo"}) {
		t.Fatalf("forgotten=%v delivered=%v bound=%v", f.forgotten, f.delivered, f.bound)
	}
}

// TestWebhookApplierTransientFailureApplies: a failure that clears on retry
// applies the delivery with no error line and no forget.
func TestWebhookApplierTransientFailureApplies(t *testing.T) {
	f := newApplierFixture(nil)
	f.recorder.err = []error{errors.New("transient")}
	f.applier.Submit(pushDelivery)
	f.applier.Wait()
	if len(f.recorder.calls) != 2 || len(f.lines) != 0 || len(f.forgotten) != 0 || !reflect.DeepEqual(f.sleeps, []time.Duration{time.Second}) {
		t.Fatalf("calls=%d lines=%v forgotten=%v sleeps=%v", len(f.recorder.calls), f.lines, f.forgotten, f.sleeps)
	}
}

// TestWebhookApplierReportsFailedForget: a forget that fails writes a second
// error line.
func TestWebhookApplierReportsFailedForget(t *testing.T) {
	f := newApplierFixture(errors.New("store down"))
	failure := errors.New("database unavailable")
	f.recorder.err = []error{failure, failure, failure}
	f.applier.Submit(pushDelivery)
	f.applier.Wait()
	if len(f.lines) != 2 || !strings.Contains(f.lines[1], `level=error msg="GitHub webhook delivery could not be forgotten" workspace=demo delivery=delivery-7`) {
		t.Fatalf("lines=%v", f.lines)
	}
}

// TestWebhookApplierMalformedPayloadIsNotRetried: a payload that cannot be
// parsed writes one error line and is neither retried nor forgotten.
func TestWebhookApplierMalformedPayloadIsNotRetried(t *testing.T) {
	f := newApplierFixture(nil)
	f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: "bad", Event: "pull_request", Body: []byte("{")})
	f.applier.Wait()
	if len(f.recorder.calls) != 0 || len(f.sleeps) != 0 || len(f.forgotten) != 0 || len(f.lines) != 1 || !strings.Contains(f.lines[0], "delivery=bad event=pull_request") {
		t.Fatalf("calls=%d sleeps=%v forgotten=%v lines=%v", len(f.recorder.calls), f.sleeps, f.forgotten, f.lines)
	}
}

// TestWebhookApplierStopsWithServiceContext: a delivery waiting for a slot
// when the service context ends is dropped without an application.
func TestWebhookApplierStopsWithServiceContext(t *testing.T) {
	f := newApplierFixture(nil)
	ctx, cancel := context.WithCancel(context.Background())
	f.applier = &WebhookApplier{Handlers: f.recorder.handlers(), MaxConcurrent: 1}
	f.applier.Start(ctx)
	f.applier.slots <- struct{}{}
	f.applier.Submit(pushDelivery)
	cancel()
	f.applier.Wait()
	if len(f.recorder.calls) != 0 {
		t.Fatalf("calls=%d after the service context ended", len(f.recorder.calls))
	}
}

// webhookBoundaryNumber carries the pull request number of a delivery to the
// step that sees its application return.
type webhookBoundaryNumber struct{}

// TestWebhookBoundarySlots: Submit returns while an earlier delivery still
// applies, and with one slot the second handler starts only after the first
// application returned. The trace proves the order. The waits have a limit only
// so that a blocked step fails the test instead of hanging it.
func TestWebhookBoundarySlots(t *testing.T) {
	var mu sync.Mutex
	var trace []string
	note := func(step string, number any) {
		mu.Lock()
		defer mu.Unlock()
		trace = append(trace, fmt.Sprintf("%s %v", step, number))
	}
	steps := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(trace)
	}
	release, entered, submitted := make(chan struct{}), make(chan int, 2), make(chan int, 2)
	applier := &WebhookApplier{
		MaxConcurrent: 1,
		Handlers: WebhookHandlers{PullRequest: func(_ context.Context, _ string, pr PullRequest) error {
			note("enter", pr.Number)
			entered <- pr.Number
			if pr.Number == 1 {
				<-release
			}
			return nil
		}},
		Run: func(ctx context.Context, attempt func(context.Context) error) error {
			err := attempt(ctx)
			note("return", ctx.Value(webhookBoundaryNumber{}))
			return err
		},
	}
	applier.Start(t.Context())
	var submitters sync.WaitGroup
	unblock := sync.OnceFunc(func() { close(release) })
	defer func() {
		unblock()
		submitters.Wait()
		applier.Wait()
	}()
	submit := func(number int) {
		submitters.Add(1)
		go func() {
			defer submitters.Done()
			applier.Submit(WebhookDelivery{
				Workspace: "demo", ID: fmt.Sprintf("slot-%d", number), Event: "pull_request",
				Body: fmt.Appendf(nil, `{"action":"opened","pull_request":{"number":%d},"repository":{"full_name":"acme/app"}}`, number),
				Carry: func(ctx context.Context) context.Context {
					return context.WithValue(ctx, webhookBoundaryNumber{}, number)
				},
			})
			submitted <- number
		}()
	}
	limit := time.After(10 * time.Second)
	await := func(step string, from <-chan int, want int) {
		t.Helper()
		select {
		case got := <-from:
			if got != want {
				t.Fatalf("%s of delivery %d, want %d; trace=%q", step, got, want, steps())
			}
		case <-limit:
			t.Fatalf("no %s of delivery %d; trace=%q", step, want, steps())
		}
	}
	submit(1)
	await("submission", submitted, 1)
	await("handler entry", entered, 1)
	if held, bound := len(applier.slots), cap(applier.slots); held != 1 || bound != 1 {
		t.Fatalf("the first handler holds %d of %d slots, want 1 of 1", held, bound)
	}
	submit(2)
	await("submission", submitted, 2)
	// The first handler is inside until the release below.
	if got, want := steps(), []string{"enter 1"}; !slices.Equal(got, want) {
		t.Fatalf("trace while the first handler runs=%q, want %q", got, want)
	}
	unblock()
	await("handler entry", entered, 2)
	submitters.Wait()
	applier.Wait()
	if got, want := steps(), []string{"enter 1", "return 1", "enter 2", "return 2"}; !slices.Equal(got, want) {
		t.Fatalf("trace=%q, want %q", got, want)
	}
}
