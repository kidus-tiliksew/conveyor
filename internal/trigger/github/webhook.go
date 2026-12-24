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
}

// WebhookHandlers apply the mapped events. A nil handler skips its events.
type WebhookHandlers struct {
	// PullRequest applies a pull_request delivery for its repository.
	PullRequest func(ctx context.Context, repository string, pr PullRequest) error
	// Checks applies a completed check_suite or check_run, or a status.
	Checks func(ctx context.Context, repository, sha string, branches []string) error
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
				PullRequests []webhookPullRequestRef `json:"pull_requests"`
			} `json:"check_suite"`
			CheckRun struct {
				HeadSHA    string `json:"head_sha"`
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
		sha, branches, refs := payload.CheckSuite.HeadSHA, []string{payload.CheckSuite.HeadBranch}, payload.CheckSuite.PullRequests
		if event == "check_run" {
			sha, branches, refs = payload.CheckRun.HeadSHA, []string{payload.CheckRun.CheckSuite.HeadBranch}, payload.CheckRun.PullRequests
		}
		for _, ref := range refs {
			branches = append(branches, ref.Head.Ref)
		}
		return checksAction(payload.Repository.FullName, sha, branches), nil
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
	// Accept reads whether the workspace may do background work now and returns
	// the context that ties the delivery to the workspace's present run. Submit
	// asks it once. Nil accepts every delivery and ties it to nothing.
	Accept func(ctx context.Context, workspace string) (context.Context, bool, error)
	// Open reads whether the workspace may do background work now, and whether
	// it is still in the run that accepted the delivery. A delivery asks it
	// before each attempt. One that waited into an archive is dropped, also
	// after the restore, and stays recorded, because the restore reads GitHub
	// instead. Nil means that every workspace may.
	Open func(ctx context.Context, workspace string) (bool, error)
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
	if a.Accept != nil {
		// A failed read decides nothing here: the attempt asks again.
		accepted, open, err := a.Accept(ctx, delivery.Workspace)
		if err == nil && !open {
			return
		}
		ctx = accepted
	}
	if a.Delivered != nil {
		a.Delivered(delivery.Workspace)
	}
	a.pending.Add(1)
	go func() {
		defer a.pending.Done()
		select {
		case a.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-a.slots }()
		a.apply(ctx, delivery)
	}()
}

// Wait returns once every submitted delivery has finished.
func (a *WebhookApplier) Wait() { a.pending.Wait() }

func (a *WebhookApplier) apply(ctx context.Context, delivery WebhookDelivery) {
	if a.Bind != nil {
		ctx = a.Bind(ctx, delivery.Workspace)
	}
	action, err := parseWebhook(delivery.Event, delivery.Body)
	if err != nil {
		// The same bytes would fail again, so a malformed payload is not
		// retried or forgotten.
		a.logf(`level=error msg="GitHub webhook delivery not applied" workspace=%s delivery=%s event=%s err=%v`, delivery.Workspace, delivery.ID, delivery.Event, err)
		return
	}
	if action == nil {
		return
	}
	delays := a.RetryDelays
	if delays == nil {
		delays = []time.Duration{time.Second, 2 * time.Second}
	}
	for attempt := 0; ; attempt++ {
		open := true
		err = nil
		if a.Open != nil {
			if open, err = a.Open(ctx, delivery.Workspace); err != nil {
				err = fmt.Errorf("read the workspace state: %w", err)
			}
		}
		if err == nil && !open {
			return
		}
		if err == nil {
			err = action(ctx, a.Handlers)
		}
		if err == nil || ctx.Err() != nil {
			return
		}
		if attempt >= len(delays) {
			break
		}
		if a.sleep(ctx, delays[attempt]) != nil {
			return
		}
	}
	a.logf(`level=error msg="GitHub webhook delivery not applied" workspace=%s delivery=%s event=%s attempts=%d err=%v`, delivery.Workspace, delivery.ID, delivery.Event, len(delays)+1, err)
	if a.Forget == nil {
		return
	}
	if forgetErr := a.Forget(ctx, delivery.Workspace, delivery.ID); forgetErr != nil {
		a.logf(`level=error msg="GitHub webhook delivery could not be forgotten" workspace=%s delivery=%s event=%s err=%v`, delivery.Workspace, delivery.ID, delivery.Event, forgetErr)
	}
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
