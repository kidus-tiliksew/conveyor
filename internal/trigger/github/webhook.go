package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GitHub webhook event mapping (feature-quiet-idle-runtime, GitHub webhook
// receiver; component-runtime, GitHub webhook applier; req-quiet-idle-runtime
// AC-3.1; DEC-99(5)). The receiver verifies, records, and submits each
// delivery; the applier parses it and calls the dispatcher, monitor, or
// intake handler on its own goroutine within 10 seconds of receipt.

// WebhookEvents are the events a workspace GitHub App subscribes.
// deployment_status carries GitHub's deployment reports to production
// feedback (feature-production-feedback-live FB-4; DEC-149(5)).
var WebhookEvents = []string{"pull_request", "check_suite", "check_run", "status", "push", "issues", "deployment_status"}

// WebhookDelivery is one accepted delivery.
type WebhookDelivery struct {
	Workspace  string
	ID         string
	Event      string
	Body       []byte
	ReceivedAt time.Time
	// Carry adds to the delivery's context what it was accepted under, such as
	// a request gate. Nil adds nothing.
	Carry func(context.Context) context.Context
}

// WebhookHandlers apply the mapped events. A nil handler skips its events.
type WebhookHandlers struct {
	// PullRequest applies a pull_request delivery for its repository.
	PullRequest func(ctx context.Context, repository string, pr PullRequest) error
	// Checks applies a completed check_suite or check_run, or a status.
	Checks func(ctx context.Context, repository, sha string, branches []string) error
	// ChecksMonitor applies the same reports to the repository monitor. It can
	// wait for minutes to read for many reports at once, so it runs beside
	// Checks, without a slot of the applier and with retries of its own.
	ChecksMonitor func(ctx context.Context, repository, sha string, branches []string) error
	// Push applies a push of ref, such as refs/heads/main.
	Push func(ctx context.Context, repository, ref string) error
	// ReadyIssue takes in an open issue labeled conveyor:ready.
	ReadyIssue func(ctx context.Context, repository string, issue Issue) error
	// DeploymentStatus applies a deployment_status delivery of any state.
	DeploymentStatus func(ctx context.Context, repository string, status DeploymentStatus) error
}

// DeploymentStatus is one deployment report of GitHub: the status's state,
// the GitHub environment name it reports, the deployment's full commit ID in
// lower case, and the time the status reports (component-production-feedback
// invariants 10 and 11).
type DeploymentStatus struct {
	State       string
	Environment string
	Commit      string
	ReportedAt  time.Time
}

// webhookAction is a parsed delivery: the handler call it maps to, or nil.
type webhookAction func(context.Context, WebhookHandlers) error

// errMalformedDelivery marks a payload that cannot be parsed; retrying the
// same bytes cannot succeed.
var errMalformedDelivery = errors.New("malformed GitHub webhook payload")

type webhookRepository struct {
	FullName string `json:"full_name"`
}

type webhookPullRequest struct {
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	MergedBy       *struct {
		Login string `json:"login"`
	} `json:"merged_by"`
	Head struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
	} `json:"base"`
}

type webhookPullRequestRef struct {
	Head struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

type failedCheckKey struct{}

// FailedCheckReported reports whether ctx applies a check_run or check_suite
// report whose own conclusion is a failure. A rerun can replace that conclusion
// on GitHub at any time, so a reader that waits must know it from the report.
func FailedCheckReported(ctx context.Context) bool {
	failed, _ := ctx.Value(failedCheckKey{}).(bool)
	return failed
}

// retriesSpentError is a failure that its handler has already retried.
type retriesSpentError struct{ error }

func (e retriesSpentError) Unwrap() error { return e.error }

// RetriesSpent marks the failure of a handler that has retried its work itself.
// The applier then ends the application instead of retrying it again.
func RetriesSpent(err error) error { return retriesSpentError{err} }

// webhookPayload decodes a JSON body, or a form body's payload field, as
// GitHub sends for a webhook configured with the form content type.
func webhookPayload(body []byte, into any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] != '{' {
		values, err := url.ParseQuery(string(trimmed))
		if err != nil || values.Get("payload") == "" {
			return errMalformedDelivery
		}
		trimmed = []byte(values.Get("payload"))
	}
	if err := json.Unmarshal(trimmed, into); err != nil {
		return fmt.Errorf("%w: %v", errMalformedDelivery, err)
	}
	return nil
}

// parseWebhook maps one delivery to its action. It returns nil for an event
// or action that applies nothing, including ping.
func parseWebhook(event string, body []byte) (webhookAction, error) {
	switch event {
	case "pull_request":
		var payload struct {
			Action      string             `json:"action"`
			PullRequest webhookPullRequest `json:"pull_request"`
			Repository  webhookRepository  `json:"repository"`
		}
		if err := webhookPayload(body, &payload); err != nil {
			return nil, err
		}
		source := payload.PullRequest
		pr := PullRequest{Number: source.Number, URL: source.HTMLURL, State: source.State, Merged: source.Merged, MergeCommitSHA: source.MergeCommitSHA, HeadSHA: source.Head.SHA, HeadRef: source.Head.Ref, BaseSHA: source.Base.SHA, Mergeable: "UNKNOWN"}
		if source.MergedBy != nil {
			pr.MergedBy = source.MergedBy.Login
		}
		repository := payload.Repository.FullName
		return func(ctx context.Context, h WebhookHandlers) error {
			if h.PullRequest == nil {
				return nil
			}
			return h.PullRequest(ctx, repository, pr)
		}, nil
	case "check_suite", "check_run":
		var payload struct {
			Action     string `json:"action"`
			CheckSuite struct {
				HeadSHA      string                  `json:"head_sha"`
				HeadBranch   string                  `json:"head_branch"`
				Conclusion   string                  `json:"conclusion"`
				PullRequests []webhookPullRequestRef `json:"pull_requests"`
			} `json:"check_suite"`
			CheckRun struct {
				HeadSHA    string `json:"head_sha"`
				Conclusion string `json:"conclusion"`
				CheckSuite struct {
					HeadBranch string `json:"head_branch"`
				} `json:"check_suite"`
				PullRequests []webhookPullRequestRef `json:"pull_requests"`
			} `json:"check_run"`
			Repository webhookRepository `json:"repository"`
		}
		if err := webhookPayload(body, &payload); err != nil {
			return nil, err
		}
		if payload.Action != "completed" {
			return nil, nil
		}
		sha, branches, refs, conclusion := payload.CheckSuite.HeadSHA, []string{payload.CheckSuite.HeadBranch}, payload.CheckSuite.PullRequests, payload.CheckSuite.Conclusion
		if event == "check_run" {
			sha, branches, refs, conclusion = payload.CheckRun.HeadSHA, []string{payload.CheckRun.CheckSuite.HeadBranch}, payload.CheckRun.PullRequests, payload.CheckRun.Conclusion
		}
		for _, ref := range refs {
			branches = append(branches, ref.Head.Ref)
		}
		apply := checksAction(payload.Repository.FullName, sha, branches)
		if conclusion != "failure" && conclusion != "timed_out" {
			return apply, nil
		}
		return func(ctx context.Context, h WebhookHandlers) error {
			return apply(context.WithValue(ctx, failedCheckKey{}, true), h)
		}, nil
	case "status":
		var payload struct {
			SHA      string `json:"sha"`
			Branches []struct {
				Name string `json:"name"`
			} `json:"branches"`
			Repository webhookRepository `json:"repository"`
		}
		if err := webhookPayload(body, &payload); err != nil {
			return nil, err
		}
		branches := make([]string, 0, len(payload.Branches))
		for _, branch := range payload.Branches {
			branches = append(branches, branch.Name)
		}
		return checksAction(payload.Repository.FullName, payload.SHA, branches), nil
	case "push":
		var payload struct {
			Ref        string            `json:"ref"`
			Deleted    bool              `json:"deleted"`
			Repository webhookRepository `json:"repository"`
		}
		if err := webhookPayload(body, &payload); err != nil {
			return nil, err
		}
		if payload.Deleted || !strings.HasPrefix(payload.Ref, "refs/heads/") {
			return nil, nil
		}
		repository, ref := payload.Repository.FullName, payload.Ref
		return func(ctx context.Context, h WebhookHandlers) error {
			if h.Push == nil {
				return nil
			}
			return h.Push(ctx, repository, ref)
		}, nil
	case "issues":
		var payload struct {
			Action string `json:"action"`
			Label  struct {
				Name string `json:"name"`
			} `json:"label"`
			Issue struct {
				Number      int             `json:"number"`
				Title       string          `json:"title"`
				Body        string          `json:"body"`
				HTMLURL     string          `json:"html_url"`
				State       string          `json:"state"`
				PullRequest json.RawMessage `json:"pull_request"`
			} `json:"issue"`
			Repository webhookRepository `json:"repository"`
		}
		if err := webhookPayload(body, &payload); err != nil {
			return nil, err
		}
		if payload.Action != "labeled" || !strings.EqualFold(payload.Label.Name, ReadyLabel) || payload.Issue.State != "open" || len(payload.Issue.PullRequest) > 0 || payload.Issue.Number <= 0 {
			return nil, nil
		}
		repository := payload.Repository.FullName
		issue := Issue{Number: payload.Issue.Number, Title: payload.Issue.Title, Body: payload.Issue.Body, URL: payload.Issue.HTMLURL}
		return func(ctx context.Context, h WebhookHandlers) error {
			if h.ReadyIssue == nil {
				return nil
			}
			return h.ReadyIssue(ctx, repository, issue)
		}, nil
	case "deployment_status":
		status, repository, err := parseDeploymentStatus(body)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, h WebhookHandlers) error {
			if h.DeploymentStatus == nil {
				return nil
			}
			return h.DeploymentStatus(ctx, repository, status)
		}, nil
	}
	return nil, nil
}

// parseDeploymentStatus decodes a deployment_status delivery. The status's
// own environment name comes first, and the deployment's environment name
// stands in when the status omits it. The time is the status's creation time,
// never the deployment's or the receipt's. A delivery without a state, an
// environment name, a full commit ID, or a creation time is malformed.
//
// Every error it returns is fixed text that names at most the field, never a
// value or a part of the payload, because the applier writes the error to the
// log (component-identity-membership invariants 45 and 46). The decoder's own
// error and the time parser's error quote payload text, so neither is
// returned or wrapped.
func parseDeploymentStatus(body []byte) (DeploymentStatus, string, error) {
	var payload struct {
		DeploymentStatus struct {
			State       string `json:"state"`
			Environment string `json:"environment"`
			CreatedAt   string `json:"created_at"`
		} `json:"deployment_status"`
		Deployment struct {
			SHA         string `json:"sha"`
			Environment string `json:"environment"`
		} `json:"deployment"`
		Repository webhookRepository `json:"repository"`
	}
	if err := decodeDeploymentStatus(body, &payload); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && deploymentStatusFields[typeErr.Field] {
			// Field is a path of the struct above, not payload text.
			return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status delivery field %s has the wrong JSON type", errMalformedDelivery, typeErr.Field)
		}
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status payload is not a JSON object", errMalformedDelivery)
	}
	status := DeploymentStatus{State: payload.DeploymentStatus.State, Environment: payload.DeploymentStatus.Environment, Commit: strings.ToLower(payload.Deployment.SHA)}
	if status.Environment == "" {
		status.Environment = payload.Deployment.Environment
	}
	switch {
	case status.State == "":
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status has no state", errMalformedDelivery)
	case status.Environment == "":
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status names no environment", errMalformedDelivery)
	case !fullCommitID(status.Commit):
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment has no full commit ID", errMalformedDelivery)
	case payload.DeploymentStatus.CreatedAt == "":
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status has no creation time", errMalformedDelivery)
	}
	reportedAt, err := time.Parse(time.RFC3339Nano, payload.DeploymentStatus.CreatedAt)
	switch {
	case err != nil:
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status delivery field deployment_status.created_at is not an RFC 3339 time", errMalformedDelivery)
	case reportedAt.IsZero():
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status has no creation time", errMalformedDelivery)
	case payload.Repository.FullName == "":
		return DeploymentStatus{}, "", fmt.Errorf("%w: deployment_status names no repository", errMalformedDelivery)
	}
	status.ReportedAt = reportedAt
	return status, payload.Repository.FullName, nil
}

// decodeDeploymentStatus decodes a JSON body, or a form body's payload
// field, as webhookPayload does, but returns the decoder's own error so that
// parseDeploymentStatus can replace it with fixed text.
func decodeDeploymentStatus(body []byte, into any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] != '{' {
		values, err := url.ParseQuery(string(trimmed))
		if err != nil || values.Get("payload") == "" {
			return errMalformedDelivery
		}
		trimmed = []byte(values.Get("payload"))
	}
	return json.Unmarshal(trimmed, into)
}

// deploymentStatusFields are the decoded field paths of a deployment_status
// payload, the only field names a malformed-delivery error may print.
var deploymentStatusFields = map[string]bool{
	"deployment_status":             true,
	"deployment_status.state":       true,
	"deployment_status.environment": true,
	"deployment_status.created_at":  true,
	"deployment":                    true,
	"deployment.sha":                true,
	"deployment.environment":        true,
	"repository":                    true,
	"repository.full_name":          true,
}

func checksAction(repository, sha string, branches []string) webhookAction {
	seen := map[string]bool{}
	unique := make([]string, 0, len(branches))
	for _, branch := range branches {
		if branch != "" && !seen[branch] {
			seen[branch] = true
			unique = append(unique, branch)
		}
	}
	return func(ctx context.Context, h WebhookHandlers) error {
		if h.Checks == nil {
			return nil
		}
		return h.Checks(ctx, repository, sha, unique)
	}
}

// WebhookApplier applies accepted deliveries asynchronously. Start binds the
// service context; Submit never blocks the receiver.
type WebhookApplier struct {
	Handlers WebhookHandlers
	// Bind returns the context a delivery applies under: the service
	// context bound to the delivery's workspace and the github-webhook
	// system actor.
	Bind func(ctx context.Context, workspace string) context.Context
	// Forget removes a delivery whose application failed for good, so a
	// redelivery from GitHub is accepted again.
	Forget func(ctx context.Context, workspace, deliveryID string) error
	// Delivered tells the timed GitHub fallback that the workspace has
	// webhook delivery (component-runtime, Timed GitHub fallback).
	Delivered func(workspace string)
	// Run runs one attempt as one piece of background work. A refusal of the
	// request gate ends the attempt, and Run returns it. Nil runs the attempt
	// directly.
	//
	// A delivery that waited into an archive is dropped, also after the
	// restore, and stays recorded, because the restore reads GitHub instead.
	Run func(ctx context.Context, attempt func(context.Context) error) error
	// Logf writes error-level lines; nil uses log.Printf.
	Logf func(string, ...any)
	// RetryDelays are the waits before the second and later attempts; nil
	// waits one and then two seconds.
	RetryDelays []time.Duration
	// Sleep waits before a retry; nil waits on a timer.
	Sleep func(context.Context, time.Duration) error
	// MaxConcurrent bounds concurrent applications; zero means eight.
	MaxConcurrent int

	once    sync.Once
	ctx     context.Context
	slots   chan struct{}
	pending sync.WaitGroup
}

// Start binds the service context. A delivery submitted before Start
// applies under context.Background.
func (a *WebhookApplier) Start(ctx context.Context) {
	a.init()
	a.ctx = ctx
}

func (a *WebhookApplier) init() {
	a.once.Do(func() {
		limit := a.MaxConcurrent
		if limit <= 0 {
			limit = 8
		}
		a.slots = make(chan struct{}, limit)
		if a.ctx == nil {
			a.ctx = context.Background()
		}
	})
}

// Submit applies one delivery on its own goroutine.
func (a *WebhookApplier) Submit(delivery WebhookDelivery) {
	a.init()
	ctx := a.ctx
	if delivery.Carry != nil {
		ctx = delivery.Carry(ctx)
	}
	if a.Delivered != nil {
		a.Delivered(delivery.Workspace)
	}
	a.pending.Add(1)
	go func() {
		defer a.pending.Done()
		switch delivery.Event {
		case "check_suite", "check_run", "status":
			if a.Handlers.ChecksMonitor != nil {
				a.applyChecks(ctx, delivery)
				return
			}
		}
		if release, ok := a.slot(ctx); ok {
			defer release()
			a.apply(ctx, delivery)
		}
	}()
}

// slot waits for a free slot of the applier. ok is false when ctx ended first.
func (a *WebhookApplier) slot(ctx context.Context) (release func(), ok bool) {
	select {
	case a.slots <- struct{}{}:
		return func() { <-a.slots }, true
	case <-ctx.Done():
		return nil, false
	}
}

// Wait returns once every submitted delivery has finished.
func (a *WebhookApplier) Wait() { a.pending.Wait() }

func (a *WebhookApplier) apply(ctx context.Context, delivery WebhookDelivery) {
	ctx, action := a.parse(ctx, delivery)
	if action == nil {
		return
	}
	a.settle(ctx, delivery, a.try(ctx, action, a.Handlers))
}

// applyChecks applies a check report to merge readiness and to the monitor at
// the same time. Neither waits for the other or repeats the other's work, and
// only merge readiness takes a slot. The delivery ends when both have ended, so
// a report that failed in both is logged and forgotten once.
func (a *WebhookApplier) applyChecks(ctx context.Context, delivery WebhookDelivery) {
	if ctx.Err() != nil {
		return
	}
	ctx, action := a.parse(ctx, delivery)
	if action == nil {
		return
	}
	monitored := make(chan application, 1)
	go func() { monitored <- a.try(ctx, action, WebhookHandlers{Checks: a.Handlers.ChecksMonitor}) }()
	ready := application{over: true}
	if release, ok := a.slot(ctx); ok {
		ready = a.try(ctx, action, a.Handlers)
		release()
	}
	a.settle(ctx, delivery, ready, <-monitored)
}

// parse binds ctx to the delivery and maps the delivery to its action, which is
// nil when there is nothing to apply.
func (a *WebhookApplier) parse(ctx context.Context, delivery WebhookDelivery) (context.Context, webhookAction) {
	if a.Bind != nil {
		ctx = a.Bind(ctx, delivery.Workspace)
	}
	action, err := parseWebhook(delivery.Event, delivery.Body)
	if err != nil {
		// The same bytes would fail again, so a malformed payload is not
		// retried or forgotten.
		a.logf(`level=error msg="GitHub webhook delivery not applied" workspace=%s delivery=%s event=%s err=%v`, delivery.Workspace, delivery.ID, delivery.Event, err)
		return ctx, nil
	}
	return ctx, action
}

// application is how the handlers of one delivery ended.
type application struct {
	// err is the failure of the last attempt, nil when an attempt succeeded.
	err error
	// over is set when the server stopped or the workspace was archived. The
	// delivery then stays recorded, because the next start or the restore reads
	// GitHub instead.
	over bool
}

func (a *WebhookApplier) retryDelays() []time.Duration {
	if a.RetryDelays != nil {
		return a.RetryDelays
	}
	return []time.Duration{time.Second, 2 * time.Second}
}

// try runs the action with handlers until an attempt succeeds, the attempts are
// used up, or the work is over.
func (a *WebhookApplier) try(ctx context.Context, action webhookAction, handlers WebhookHandlers) application {
	delays := a.retryDelays()
	for attempt := 0; ; attempt++ {
		err := a.attempt(ctx, action, handlers)
		if err == nil {
			return application{}
		}
		if refused := RequestRefused(err); ctx.Err() != nil || refused != nil && !refused.Unread {
			return application{over: true}
		}
		var spent retriesSpentError
		if attempt >= len(delays) || errors.As(err, &spent) {
			return application{err: err}
		}
		if a.sleep(ctx, delays[attempt]) != nil {
			return application{over: true}
		}
	}
}

// settle writes one error line for a delivery that failed for good and forgets
// it, so that GitHub can send it again.
func (a *WebhookApplier) settle(ctx context.Context, delivery WebhookDelivery, applications ...application) {
	var failures []error
	over := false
	for _, applied := range applications {
		failures = append(failures, applied.err)
		over = over || applied.over
	}
	err := errors.Join(failures...)
	if err == nil {
		return
	}
	a.logf(`level=error msg="GitHub webhook delivery not applied" workspace=%s delivery=%s event=%s attempts=%d err=%v`, delivery.Workspace, delivery.ID, delivery.Event, len(a.retryDelays())+1, err)
	if over || a.Forget == nil {
		return
	}
	if forgetErr := a.Forget(ctx, delivery.Workspace, delivery.ID); forgetErr != nil {
		a.logf(`level=error msg="GitHub webhook delivery could not be forgotten" workspace=%s delivery=%s event=%s err=%v`, delivery.Workspace, delivery.ID, delivery.Event, forgetErr)
	}
}

// attempt applies the delivery once. A handler can write before its first
// GitHub request, so the gate is asked first.
func (a *WebhookApplier) attempt(ctx context.Context, action webhookAction, handlers WebhookHandlers) error {
	apply := func(ctx context.Context) error {
		if err := CheckRequestGate(ctx); err != nil {
			return err
		}
		return action(ctx, handlers)
	}
	if a.Run != nil {
		return a.Run(ctx, apply)
	}
	return apply(ctx)
}

func (a *WebhookApplier) sleep(ctx context.Context, delay time.Duration) error {
	if a.Sleep != nil {
		return a.Sleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *WebhookApplier) logf(format string, args ...any) {
	if a.Logf != nil {
		a.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}
