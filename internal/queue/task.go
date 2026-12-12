// Package queue defines the durable job contracts without importing the
// dispatcher. Keeping args in a neutral package lets the store enqueue jobs
// transactionally while handlers remain in internal/dispatch
// (component-durable-queue).
package queue

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	// The initial execution counts toward MaxAttempts, so five scheduled
	// retries require six total executions (component-durable-queue).
	DispatchTaskRetryLimit    = 5
	DispatchTaskMaxAttempts   = DispatchTaskRetryLimit + 1
	DispatchRetryInitialDelay = 10 * time.Second
	DispatchRetryMaximumDelay = 5 * time.Minute
)

// DispatchTaskRetryDelay returns the bounded T12/T13 backoff for the attempt
// that just failed (component-durable-queue).
func DispatchTaskRetryDelay(attempt int) time.Duration {
	delay := DispatchRetryInitialDelay
	for step := 1; step < attempt && delay < DispatchRetryMaximumDelay; step++ {
		if delay > DispatchRetryMaximumDelay/2 {
			return DispatchRetryMaximumDelay
		}
		delay *= 2
	}
	if delay > DispatchRetryMaximumDelay {
		return DispatchRetryMaximumDelay
	}
	return delay
}

type DispatchTaskArgs struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
}

func (DispatchTaskArgs) Kind() string { return "dispatch_task" }

// UniqueKey is the per-workspace key one active job may hold at a time.
func (a DispatchTaskArgs) UniqueKey() string { return a.TaskID }

type ReviewPublicationArgs struct {
	WorkspaceID       string `json:"workspace_id"`
	ReviewWorkOrderID string `json:"review_work_order_id"`
}

func (ReviewPublicationArgs) Kind() string { return "review_publication" }

func (a ReviewPublicationArgs) UniqueKey() string { return a.ReviewWorkOrderID }

type GitHubIssuePublicationArgs struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
}

func (GitHubIssuePublicationArgs) Kind() string { return "github_issue_publication" }

func (a GitHubIssuePublicationArgs) UniqueKey() string { return a.TaskID }

// ReviewPolicyStatusArgs names one head's conveyor/review-policy
// publication (component-git-delivery invariant 37). One active job per task
// and head: a later intent for the same head joins the active job, whose
// handler re-reads the head's requirements before its forge call.
type ReviewPolicyStatusArgs struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
	HeadSHA     string `json:"head_sha"`
}

func (ReviewPolicyStatusArgs) Kind() string { return "review_policy_status" }

func (a ReviewPolicyStatusArgs) UniqueKey() string { return a.TaskID + "@" + a.HeadSHA }

type PullRequestCloseArgs struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
}

func (PullRequestCloseArgs) Kind() string        { return "pull_request.close" }
func (a PullRequestCloseArgs) UniqueKey() string { return a.TaskID }

// EmailSendMaxAttempts is the attempt limit producers pass when they enqueue
// email_send: the first send and five retries (component-email-delivery
// invariant 8; req-outbound-email AC-3.1). The registration sets the delay
// between attempts, not their number.
const EmailSendMaxAttempts = 6

// EmailSendArgs is one outbound email for the durable email_send job
// (component-email-delivery invariant 8;
// feature-email-and-operator-notifications, Change). IdempotencyKey is the
// job key, so an enqueue for a key whose job is still active collapses into
// that job, and a finished key can enqueue again as a new generation. The
// worker passes the key unchanged to the transport. The handler takes the
// workspace from the runtime envelope, never from WorkspaceID.
//
// RecipientUserID and RecipientWorkspaceIDs name the person the email is for
// and the workspaces it reports on. When RecipientUserID is set, the worker
// runs the dispatcher's recipient check with both fields before each send
// attempt (component-operator-notifications invariants 7 and 9). An email for
// no person, such as an address-only message, leaves both empty.
type EmailSendArgs struct {
	WorkspaceID           string            `json:"workspace_id"`
	IdempotencyKey        string            `json:"idempotency_key"`
	To                    string            `json:"to"`
	Subject               string            `json:"subject"`
	Text                  string            `json:"text"`
	HTML                  string            `json:"html,omitempty"`
	ReplyTo               string            `json:"reply_to,omitempty"`
	Headers               map[string]string `json:"headers,omitempty"`
	RecipientUserID       string            `json:"recipient_user_id,omitempty"`
	RecipientWorkspaceIDs []string          `json:"recipient_workspace_ids,omitempty"`
}

func (EmailSendArgs) Kind() string { return "email_send" }

// UniqueKey is the idempotency key: one active job per key and workspace.
func (a EmailSendArgs) UniqueKey() string { return a.IdempotencyKey }

// NotificationDigestArgs is one person's scheduled digest flush
// (component-operator-notifications, Public surfaces, invariants 9 and 10;
// feature-email-and-operator-notifications, Change, durable-queue row). The
// producer enqueues it with logqueue.EnqueueAt for DeliverAfter, so no
// statement runs until the deadline. The key holds the person and the window,
// so the entries of one window share one active job. The handler takes the
// workspace from the runtime envelope and refuses arguments that name
// another workspace.
type NotificationDigestArgs struct {
	WorkspaceID  string    `json:"workspace_id"`
	UserID       string    `json:"user_id"`
	WindowKey    string    `json:"window_key"`
	DeliverAfter time.Time `json:"deliver_after"`
}

func (NotificationDigestArgs) Kind() string { return "notification_digest" }

// UniqueKey is <user_id>:<window_key>.
func (a NotificationDigestArgs) UniqueKey() string { return a.UserID + ":" + a.WindowKey }

// CompanionWebhookMaxAttempts bounds a companion_webhook_delivery job to
// five total executions, the first included (component-companions, State
// and failure).
const CompanionWebhookMaxAttempts = 5

// CompanionWebhookDeliveryArgs is one signed outbound webhook delivery of a
// Companion wakeup event to one connection (req-companion-connections
// AC-4.2; component-companions, Public surfaces). The producer builds Body,
// Timestamp, and Signature once, when it enqueues the job, so every attempt
// sends the same bytes, also after the connection's signing secret rotates.
// Body holds the IDs-only event JSON. No field holds a secret: Signature is
// sha256=<lowercase hex HMAC-SHA256> of Timestamp, one '.' byte, and Body.
// DeliveryID is the job key, so a repeated enqueue of the same event for the
// same connection collapses into the active job. The handler takes the
// workspace from the runtime envelope and refuses arguments that name
// another workspace.
type CompanionWebhookDeliveryArgs struct {
	WorkspaceID string          `json:"workspace_id"`
	CompanionID string          `json:"companion_id"`
	DeliveryID  string          `json:"delivery_id"`
	EventID     string          `json:"event_id"`
	EventType   string          `json:"event_type"`
	Timestamp   string          `json:"timestamp"`
	Signature   string          `json:"signature"`
	Body        json.RawMessage `json:"body"`
}

func (CompanionWebhookDeliveryArgs) Kind() string { return "companion_webhook_delivery" }

// UniqueKey is the delivery ID: one active job per delivery.
func (a CompanionWebhookDeliveryArgs) UniqueKey() string { return a.DeliveryID }

type OrderClockArgs struct {
	WorkspaceID string `json:"workspace_id"`
}

func (OrderClockArgs) Kind() string { return "order_clock" }

// Identity decodes a job's workspace and unique key from its encoded args
// by kind. The clock has no key: it is periodic, not queued per entity.
func Identity(kind string, args []byte) (workspace, key string, ok bool) {
	var decoded struct {
		WorkspaceID       string `json:"workspace_id"`
		TaskID            string `json:"task_id"`
		ReviewWorkOrderID string `json:"review_work_order_id"`
		HeadSHA           string `json:"head_sha"`
		IdempotencyKey    string `json:"idempotency_key"`
		UserID            string `json:"user_id"`
		WindowKey         string `json:"window_key"`
		DeliveryID        string `json:"delivery_id"`
	}
	if err := json.Unmarshal(args, &decoded); err != nil {
		return "", "", false
	}
	switch kind {
	case DispatchTaskArgs{}.Kind(), GitHubIssuePublicationArgs{}.Kind(), PullRequestCloseArgs{}.Kind():
		return decoded.WorkspaceID, decoded.TaskID, decoded.TaskID != ""
	case ReviewPublicationArgs{}.Kind():
		return decoded.WorkspaceID, decoded.ReviewWorkOrderID, decoded.ReviewWorkOrderID != ""
	case ReviewPolicyStatusArgs{}.Kind():
		key := ReviewPolicyStatusArgs{TaskID: decoded.TaskID, HeadSHA: decoded.HeadSHA}.UniqueKey()
		return decoded.WorkspaceID, key, decoded.TaskID != "" && decoded.HeadSHA != ""
	case EmailSendArgs{}.Kind():
		return decoded.WorkspaceID, decoded.IdempotencyKey, decoded.IdempotencyKey != ""
	case CompanionWebhookDeliveryArgs{}.Kind():
		return decoded.WorkspaceID, decoded.DeliveryID, decoded.DeliveryID != ""
	case NotificationDigestArgs{}.Kind():
		key := NotificationDigestArgs{UserID: decoded.UserID, WindowKey: decoded.WindowKey}.UniqueKey()
		return decoded.WorkspaceID, key, decoded.UserID != "" && decoded.WindowKey != ""
	}
	return decoded.WorkspaceID, "", false
}

// VerificationPublicationArgs names the single typed per-PR publication stream
// (component-verification-publication) for a PR. The
// runtime envelope is authoritative; persisted legacy args are handled separately.
type VerificationPublicationArgs struct {
	WorkspaceID       string `json:"workspace_id"`
	Repository        string `json:"repository"`
	PullRequestNumber int    `json:"pull_request_number"`
}

func (VerificationPublicationArgs) Kind() string { return "verification_publication_delivery" }
func (a VerificationPublicationArgs) UniqueKey() string {
	return a.Repository + "#" + strconv.Itoa(a.PullRequestNumber)
}
func (a VerificationPublicationArgs) ValidWorkspace(trusted string) bool {
	if trusted == "" || a.WorkspaceID != trusted || a.PullRequestNumber <= 0 || len(a.Repository) > 255 {
		return false
	}
	parts := strings.Split(a.Repository, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r)) {
				return false
			}
		}
	}
	return true
}
