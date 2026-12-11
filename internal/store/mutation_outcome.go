package store

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// MutationOutcome is the outcome of one store call that can commit a task
// mutation or leave stored state as it is: attaching a task branch, changing
// task context, deciding a task context proposal, approving a planning
// bundle, changing task dependencies, and starting a task over. The backend
// owns it. It notes a change only after the transaction that wrote the change
// committed, and keeps that note when a later read for the response fails.
// A call that wrote nothing, such as attaching the branch the task already
// uses, an empty context change, a repeated proposal decision, an approval of
// an already approved bundle, or a request-id replay, notes nothing. So does
// a refusal, a rollback, and a failure before the commit
// (component-operator-notifications invariant 17; req-operator-notifications
// AC-5.2, AC-5.4).
//
// The outcome travels in the call's context, beside the response payload,
// so no response field, status, error text, or error match changes. A caller
// that wants the outcome passes WithMutationOutcome's context to exactly one
// call and reads the outcome after it returns. A nil outcome reads as no
// commit.
type MutationOutcome struct {
	committed     atomic.Bool
	subscriptions atomic.Bool
}

type mutationOutcomeKey struct{}

// WithMutationOutcome returns ctx carrying a fresh outcome for the next store
// call, and that outcome.
func WithMutationOutcome(ctx context.Context) (context.Context, *MutationOutcome) {
	outcome := &MutationOutcome{}
	return context.WithValue(ctx, mutationOutcomeKey{}, outcome), outcome
}

func mutationOutcomeFrom(ctx context.Context) *MutationOutcome {
	outcome, _ := ctx.Value(mutationOutcomeKey{}).(*MutationOutcome)
	return outcome
}

// NoteMutationCommitted records that the call committed a change. A backend
// calls it after its commit returned, and only when the transaction wrote the
// change. Without an outcome in ctx it does nothing.
func NoteMutationCommitted(ctx context.Context) {
	if outcome := mutationOutcomeFrom(ctx); outcome != nil {
		outcome.committed.Store(true)
	}
}

// NoteSubscriptionsRecorded records that the call's backend owned the
// automatic task subscriptions of its committed change: its own transaction
// recorded each one, or logged it as not recorded when a subscription write
// failed. The caller records none, because a write after the commit could
// land after a worker routed the change (component-operator-notifications
// invariant 17). A backend calls it after its commit returned. Without an
// outcome in ctx it does nothing.
func NoteSubscriptionsRecorded(ctx context.Context) {
	if outcome := mutationOutcomeFrom(ctx); outcome != nil {
		outcome.subscriptions.Store(true)
	}
}

// Committed reports whether the call committed a change.
func (o *MutationOutcome) Committed() bool {
	return o != nil && o.committed.Load()
}

// SubscriptionsRecorded reports whether the call's backend owned the
// automatic task subscriptions of its committed change, as
// NoteSubscriptionsRecorded describes.
func (o *MutationOutcome) SubscriptionsRecorded() bool {
	return o != nil && o.subscriptions.Load()
}

// PersonUserID returns the user ID of a human actor whose ID has the form
// user:<id>, or "" for every other actor. Only such a person is subscribed
// to a task or skipped as the actor of a notification
// (component-operator-notifications invariants 5, 14, and 17).
func PersonUserID(actorID string, role core.ActorRole) string {
	if role != core.ActorHuman {
		return ""
	}
	id, ok := strings.CutPrefix(strings.TrimSpace(actorID), "user:")
	if !ok || id == "" || strings.ContainsAny(id, ": \t\r\n") {
		return ""
	}
	return id
}

// TaskSubscriptionWrite is one automatic task subscription a backend records
// inside the transaction of the change that causes it. Override replaces an
// unsubscribed row (assignment); otherwise an unsubscribed row stays
// (creation and participation) (component-operator-notifications
// invariant 17).
type TaskSubscriptionWrite struct {
	WorkspaceID string
	TaskID      string
	UserID      string
	Override    bool
}

// StartOverSubscriptions lists the automatic subscriptions of a committed
// start over, in the order they are recorded: the acting person's
// participation in the original task, the same person as the successor's
// creator, and the successor's assignee. A non-person actor subscribes
// nobody as participant or creator. The assignee is subscribed whoever acts
// (req-operator-notifications AC-5.2, AC-5.3, AC-5.4).
func StartOverSubscriptions(ctx context.Context, old, successor core.Task) []TaskSubscriptionWrite {
	var writes []TaskSubscriptionWrite
	actor := ActorFromContext(ctx)
	if person := PersonUserID(actor.ID, actor.Role); person != "" {
		writes = append(writes,
			TaskSubscriptionWrite{WorkspaceID: old.Workspace, TaskID: old.ID, UserID: person},
			TaskSubscriptionWrite{WorkspaceID: successor.Workspace, TaskID: successor.ID, UserID: person})
	}
	if successor.Assignee != nil && successor.Assignee.UserID != "" {
		writes = append(writes, TaskSubscriptionWrite{WorkspaceID: successor.Workspace, TaskID: successor.ID, UserID: successor.Assignee.UserID, Override: true})
	}
	return writes
}

// TaskStartOverSubscriptionStep is the fault step at which a start over
// records each automatic subscription. A fault there fails that one
// subscription, which the backend logs, and never the start over.
const TaskStartOverSubscriptionStep = "subscription"

// TaskStartOverSubscriptionInsertStep is the fault step at which a start
// over has read a participation or creation key without a lock, found no
// row, and is about to insert one. A fault there fails that one
// subscription, which the backend logs. A fixture can also pause there.
const TaskStartOverSubscriptionInsertStep = "subscription-insert"

// TaskStartOverSubscribedStep is the fault step after the start over recorded
// its subscriptions and before its transaction commits.
const TaskStartOverSubscribedStep = "subscribed"

// StartOverSubscriptionLog is the log line of a start-over subscription that
// was not recorded. It names the workspace and task and a redacted error.
const StartOverSubscriptionLog = "task subscription not recorded: the write failed. workspace=%s task=%s error=%q"
