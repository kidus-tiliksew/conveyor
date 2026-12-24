package httpapi

import (
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Bounds of off-request feedback report and reply-link notifications
// (component-operator-notifications v6 invariants 11, 14, and 20; DEC-171(4)).
const (
	feedbackNotificationSlots   = 8
	feedbackNotificationTimeout = 30 * time.Second
)

// feedbackNotificationRunner runs committed feedback notifications off the
// HTTP request on a fixed number of nonblocking slots with no backlog. Each
// admitted request starts one goroutine with a single bounded background
// context so senders receive a complete response before notification reads,
// writes, or enqueues run. Saturated requests skip notification work with one
// plain-English log line carrying IDs only.
type feedbackNotificationRunner struct {
	slots   chan struct{}
	timeout time.Duration
	running sync.WaitGroup
	started atomic.Int64
}

func newFeedbackNotificationRunner(slots int, timeout time.Duration) *feedbackNotificationRunner {
	if slots <= 0 {
		slots = feedbackNotificationSlots
	}
	if timeout <= 0 {
		timeout = feedbackNotificationTimeout
	}
	return &feedbackNotificationRunner{
		slots:   make(chan struct{}, slots),
		timeout: timeout,
	}
}

func (s *Server) feedbackNotifier() *feedbackNotificationRunner {
	s.feedbackNotificationsOnce.Do(func() {
		timeout := s.feedbackNotificationTimeout
		if timeout <= 0 {
			timeout = feedbackNotificationTimeout
		}
		s.feedbackNotifications = newFeedbackNotificationRunner(feedbackNotificationSlots, timeout)
	})
	return s.feedbackNotifications
}

// wait returns when all admitted feedback notification jobs have finished and
// released their slots. Tests use it.
func (r *feedbackNotificationRunner) wait() { r.running.Wait() }

// startedCount reports how many notification jobs were admitted. Tests use it.
func (r *feedbackNotificationRunner) startedCount() int64 { return r.started.Load() }

// start acquires one nonblocking slot before starting one goroutine for run.
// If all slots are busy, it logs skipFormat/skipArgs and returns false without
// starting any goroutine. The slot stays held until run exits, even after the
// job deadline passes, and any panic is contained and logged with IDs only.
func (r *feedbackNotificationRunner) start(
	logf func(string, ...any),
	skipFormat string,
	skipArgs []any,
	faultFormat string,
	faultArgs []any,
	run func(context.Context),
) bool {
	select {
	case r.slots <- struct{}{}:
	default:
		logf(skipFormat, skipArgs...)
		return false
	}
	r.started.Add(1)
	r.running.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	go func() {
		defer r.running.Done()
		defer func() { <-r.slots }()
		defer cancel()
		defer func() {
			if recovered := recover(); recovered != nil {
				logf(faultFormat, faultArgs...)
			}
		}()
		run(ctx)
	}()
	return true
}

func feedbackNotificationLogf(router *notifications.Router) func(string, ...any) {
	if router != nil && router.Logf != nil {
		return router.Logf
	}
	return log.Printf
}

// acceptFeedbackNotification reads the run of the workspace that a notification
// belongs to. An archived workspace starts none. The router asks again before
// it routes, so an archive after this read still ends the notification. The
// read is outside the job, because the job's deadline is for its own reads.
func (s *Server) acceptFeedbackNotification(workspaceID string) (store.WorkspaceRun, bool) {
	archives, _ := s.workspaceArchives()
	ctx, cancel := context.WithTimeout(context.Background(), feedbackOpenTimeout)
	defer cancel()
	run, err := acceptWorkspaceRun(ctx, archives, workspaceID)
	return run, err == nil
}

// dispatchFeedbackReportNotifications hands a committed report request's
// created report IDs to the server's bounded notification runner. It checks
// Enabled and the created-ID guard before taking a slot, clones the IDs, and
// captures only immutable values and interfaces so no request, writer, key, or
// raw input survives the handler.
func (s *Server) dispatchFeedbackReportNotifications(reader notifications.FeedbackReportsReader, workspaceID, environmentID string, created []string) bool {
	router := s.Notifier
	if !router.Enabled() || len(created) == 0 {
		return false
	}
	reportIDs := slices.Clone(created)
	joinedIDs := strings.Join(reportIDs, ",")
	run, accepted := s.acceptFeedbackNotification(workspaceID)
	if !accepted {
		return false
	}
	logf := feedbackNotificationLogf(router)
	return s.feedbackNotifier().start(
		logf,
		"Conveyor skipped feedback report notifications because all notification slots are busy. workspace=%s environment_id=%s report_id=%s",
		[]any{workspaceID, environmentID, joinedIDs},
		"Conveyor stopped feedback report notifications after an internal fault. workspace=%s environment_id=%s report_id=%s",
		[]any{workspaceID, environmentID, joinedIDs},
		func(ctx context.Context) {
			scoped := store.WithWorkspaceRun(store.WithWorkspace(store.WithActor(ctx, store.SystemActor("notifications")), workspaceID), run)
			router.NotifyFeedbackReports(scoped, reader, workspaceID, environmentID, reportIDs)
		},
	)
}

// dispatchReplyMessageNotification hands a committed reply message's stored,
// redacted report to the server's bounded notification runner. It checks
// Enabled and the report guard before taking a slot and captures only values
// and readers so no request, writer, link secret, or raw input survives the
// handler.
func (s *Server) dispatchReplyMessageNotification(crates notifications.CrateNameReader, workspaceID string, report store.FeedbackReport, crateID string) bool {
	router := s.Notifier
	if workspaceID == "" || !router.Enabled() || report.ID == "" {
		return false
	}
	logf := feedbackNotificationLogf(router)
	reportID := report.ID
	run, accepted := s.acceptFeedbackNotification(workspaceID)
	if !accepted {
		return false
	}
	return s.feedbackNotifier().start(
		logf,
		"Conveyor skipped reply message notifications because all notification slots are busy. workspace=%s crate_id=%s report_id=%s",
		[]any{workspaceID, crateID, reportID},
		"Conveyor stopped reply message notifications after an internal fault. workspace=%s crate_id=%s report_id=%s",
		[]any{workspaceID, crateID, reportID},
		func(ctx context.Context) {
			scoped := store.WithWorkspaceRun(store.WithWorkspace(store.WithActor(ctx, store.SystemActor("notifications")), workspaceID), run)
			router.NotifyReplyMessage(scoped, crates, workspaceID, report, crateID)
		},
	)
}
