package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The queue port.
//
// Everything above the queue talks to these types. The queue owns the
// durable job streams, the worker loop, retries, stuck-job rescue, and the
// periodic clock; the dispatcher owns what a job means. The implementation
// is internal/queue/logqueue, on the event log.

// Job is one unit of work handed to a handler.
type Job struct {
	// WorkspaceID is supplied by the partitioned runtime, never decoded from Args.
	WorkspaceID string
	// ID is the driver's identity for the row, opaque to handlers.
	ID string
	// Kind matches the registration the driver routed the job to.
	Kind string
	// Attempt is 1 on the first execution; MaxAttempts bounds retries the
	// way the enqueuer configured them.
	Attempt     int
	MaxAttempts int
	// Args is the JSON the enqueuer stored; DecodeArgs recovers the type.
	Args json.RawMessage
}

// DecodeArgs recovers the typed arguments a job was enqueued with.
func DecodeArgs[T any](job Job) (T, error) {
	var args T
	if err := json.Unmarshal(job.Args, &args); err != nil {
		return args, fmt.Errorf("queue: decode %s args: %w", job.Kind, err)
	}
	return args, nil
}

// ArgsWorkspaceMatches reports whether the workspace a job's arguments name is
// the workspace of the log partition that holds the job. A handler calls it
// right after it decodes the arguments. On false it completes the job with no
// read, no write, and no outside call, because a retry cannot repair the job.
// On true it works in job.WorkspaceID. The comparison is exact, and a job with
// no partition workspace matches nothing (component-durable-queue, How it
// works, step 1).
func ArgsWorkspaceMatches(job Job, argsWorkspace string) bool {
	return job.WorkspaceID != "" && argsWorkspace == job.WorkspaceID
}

// Handler works one job. Returning nil completes it; returning a SnoozeError
// reschedules the same row after its duration without counting a failure;
// any other error records a failed attempt and the driver retries per the
// registration's delay until MaxAttempts.
type Handler func(ctx context.Context, job Job) error

// SnoozeError asks the driver to run the same job again later. It is an
// error only so a handler can express it through its single return value.
type SnoozeError struct{ Duration time.Duration }

func (e *SnoozeError) Error() string {
	return fmt.Sprintf("queue: snooze %s", e.Duration)
}

// Snooze builds a SnoozeError.
func Snooze(d time.Duration) error { return &SnoozeError{Duration: d} }

// Registration binds a kind to its handler and retry policy.
type Registration struct {
	Kind   string
	Handle Handler
	// RetryDelay, when set, decides how long after a failed attempt the next
	// one runs. Nil uses the driver's default backoff.
	RetryDelay func(attempt int) time.Duration
	// Discarded, when set, applies the owner's stop for a job that has used
	// its last attempt, before the driver records the discard: on rescue of a
	// stuck claim, whose handler recorded no outcome, and after a handler's
	// failed last attempt, whose own failure outcome may not have persisted.
	// reason is the error to record. The driver retries it until it returns
	// nil, with the job still active, so it must be idempotent, and it returns
	// nil for a failure no retry can repair. The driver renews the job's claim
	// with an expected-version append before each call, so only the claim's
	// holder runs it. ctx ends before that claim can go stale, and the handler
	// must make no write after ctx ends (component-durable-queue, Handlers).
	Discarded func(ctx context.Context, job Job, reason string) error
	// HideKeyInLogs, when set, keeps the kind's unique key out of the
	// driver's own process log lines and the error text it logs. The driver
	// names such a job by a key-free label instead. The stream, the handler's
	// job ID, the stored events, and the outcome text do not change. The kind
	// owner sets it when its key is sensitive, as email_send does for its
	// idempotency key (component-email-delivery invariant 8;
	// component-durable-queue invariant 11).
	HideKeyInLogs bool
}

// Runtime is the worker side of a driver. Register every kind before Start.
type Runtime interface {
	Register(registration Registration)
	// EnsureWorkspace creates the workspace's queues and periodic clock,
	// idempotently. Startup calls it for every known workspace; a workspace
	// created later is added through the same call.
	EnsureWorkspace(workspace string) error
	Start(ctx context.Context) error
	// Stop drains: running jobs finish, no new ones start.
	Stop(ctx context.Context) error
	// StopAndCancel interrupts running jobs. The dispatcher's shutdown
	// marker distinguishes this from a stage deadline.
	StopAndCancel(ctx context.Context) error
}
