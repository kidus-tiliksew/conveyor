package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Automatic task subscriptions of REST and MCP writes
// (req-operator-notifications AC-5.2, AC-5.3, AC-5.4;
// component-operator-notifications invariants 11, 14, and 17; DEC-163(4),
// (5)). A handler whose committed write subscribes a person takes the
// routing barrier first (holdRouting). Every notification its nested
// callbacks route waits until the handler has recorded the subscription
// and released the barrier, so routing reads the subscription the same write
// caused. Each subscription is advisory: a failure is logged and never
// changes the handler's answer.

// subscriptions returns the automatic subscription recorder. It shares the
// notifier's store, clock, and log, and falls back to the backend's
// notification store when no notifier is wired. It never depends on
// outbound mail (invariant 11).
func (s *Server) subscriptions() notifications.Subscriptions {
	if s.Notifier != nil && s.Notifier.Store != nil {
		return s.Notifier.Subscriptions()
	}
	return notifications.Subscriptions{Store: s.Notifications}
}

// holdRouting gives the request the routing barrier and the assignment hook
// of the server's subscription recorder, and returns the release that runs
// every routing step the barrier held. The caller defers the release, so it
// runs after the handler's subscription writes and outside every
// transaction and task side-effect lock.
func (s *Server) holdRouting(r *http.Request) (*http.Request, func()) {
	ctx := taskops.WithAssignmentHook(r.Context(), s.subscriptions().AssignmentHook())
	ctx, release := s.Notifier.HoldRouting(ctx)
	return r.WithContext(ctx), release
}

// requestWorkspace returns workspaceID, or the request's workspace when it is
// empty.
func requestWorkspace(ctx context.Context, workspaceID string) string {
	if workspaceID != "" {
		return workspaceID
	}
	workspaceID, _ = store.WorkspaceFromContext(ctx)
	return workspaceID
}

// participate subscribes the person who made the committed change to the
// task, unless that person unsubscribed from it (AC-5.4). A non-person actor
// records nothing.
func (s *Server) participate(ctx context.Context, workspaceID, taskID string) {
	s.subscriptions().Participant(ctx, requestWorkspace(ctx, workspaceID), taskID)
}

// subscribeCreated subscribes the person who created the task and the
// task's initial assignee (AC-5.2, AC-5.3).
func (s *Server) subscribeCreated(ctx context.Context, workspaceID string, task core.Task) {
	assignee := ""
	if task.Assignee != nil {
		assignee = task.Assignee.UserID
	}
	workspaceID = requestWorkspace(ctx, workspaceID)
	if workspaceID == "" {
		workspaceID = task.Workspace
	}
	s.subscriptions().Created(ctx, workspaceID, task.ID, assignee)
}

// approvalCommitted reports whether an approval or merge act committed a
// change: it succeeded; it recorded the person's approval and answered that
// the task is still short of its required approvals (req-risk-based-review
// AC-8.7); it recorded the approval and a later evaluation failed
// (ApprovalRecordedError); or a merge act failed after its merge.requested
// or recorded approval committed (MergeAttemptRecordedError). A refusal that
// recorded nothing is not a commit (component-operator-notifications
// invariant 17).
func approvalCommitted(err error) bool {
	if err == nil {
		return true
	}
	var pending *dispatch.RiskApprovalPending
	var recorded *dispatch.ApprovalRecordedError
	var attempted *dispatch.MergeAttemptRecordedError
	return (errors.As(err, &pending) && pending.Recorded) || errors.As(err, &recorded) || errors.As(err, &attempted)
}
