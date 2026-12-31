package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// RunAutomaticFixes is the system intake of automatic fixes for the context's
// workspace. The daemon calls it when it starts and after a change commits, so a
// queued fix survives a restart and needs no request. It counts the fixes that
// failed, and then files the fix tasks that are due. It returns when it has to run
// again, or the zero time when nothing waits.
//
// It is the only code that turns a report into a task. The report routes store
// what a watcher sent, and dispatch and the gates read the task's frozen policy
// and never the report.
func (s *Server) RunAutomaticFixes(ctx context.Context, now time.Time) (time.Time, error) {
	backend, ok := s.Store.(store.AutoFixStore)
	workspace, bound := store.WorkspaceFromContext(ctx)
	if !ok || !bound || s.ConfigStore == nil || s.ConfigProvider == nil {
		return time.Time{}, nil
	}
	var errs []error
	ended, err := backend.ListEndedAutoFixReports(ctx, store.AutoFixPageLimit)
	if err != nil {
		return time.Time{}, fmt.Errorf("list ended automatic fixes: %w", err)
	}
	for _, reportID := range ended {
		if _, err := backend.SettleAutoFixes(ctx, reportID, now); err != nil {
			errs = append(errs, fmt.Errorf("settle the automatic fixes of report %s: %w", reportID, err))
		}
	}
	due, err := backend.ListDueAutoFixes(ctx, now, store.AutoFixPageLimit)
	if err != nil {
		return time.Time{}, errors.Join(append(errs, fmt.Errorf("list due automatic fixes: %w", err))...)
	}
	for _, candidate := range due {
		// A workspace that is archived during the pass files nothing more.
		if refused := store.CheckWorkspaceRun(ctx); refused != nil {
			return time.Time{}, refused
		}
		err := s.fileAutomaticFix(ctx, backend, workspace, candidate, now)
		if err == nil {
			continue
		}
		log.Printf("auto_fix workspace=%s report_id=%s outcome=failed error=%q", workspace, candidate.ReportID, redactedErrorLogText(err))
		// The report stays in the Inbox while its fix waits, so a person sees it
		// when the workspace is not set up for one.
		if err := backend.DeferAutoFix(ctx, candidate.ReportID, candidate.Occurrence, now.Add(store.AutoFixRetry)); err != nil {
			errs = append(errs, fmt.Errorf("defer the automatic fix of report %s: %w", candidate.ReportID, err))
		}
	}
	if len(errs) > 0 {
		return time.Time{}, errors.Join(errs...)
	}
	if len(ended) >= store.AutoFixPageLimit {
		return now, nil
	}
	next, _, err := backend.NextAutoFix(ctx)
	return next, err
}

// fileAutomaticFix files one due request. A settings change between the read of
// the settings and the filing is read again once.
func (s *Server) fileAutomaticFix(ctx context.Context, backend store.AutoFixStore, workspace string, candidate store.AutoFixCandidate, now time.Time) error {
	for attempt := 0; ; attempt++ {
		// The version is read first. When the filing then finds the same version,
		// these settings are the stored ones.
		authority, err := s.interviewBuildAuthority(ctx)
		if err != nil {
			return err
		}
		task, err := store.NewAutoFixTask(authority.Settings, workspace, candidate, now)
		if err != nil {
			return err
		}
		result, err := backend.FileAutoFix(ctx, store.AutoFixFiling{ReportID: candidate.ReportID, Occurrence: candidate.Occurrence, ConfigVersion: authority.ConfigVersion, Task: task, Now: now})
		if errors.Is(err, store.ErrAutoFixSettingsChanged) && attempt == 0 {
			continue
		}
		if err != nil {
			return err
		}
		switch result {
		case store.AutoFixResultFiled:
			log.Printf("auto_fix workspace=%s report_id=%s outcome=filed task=%s", workspace, candidate.ReportID, task.ID)
			if s.OnCreate != nil {
				s.OnCreate(ctx, task.ID)
			}
		case store.AutoFixResultWaiting:
			// The answer about the last fix may have been asked for by a server
			// that stopped, so the wait asks again.
			if env, live := s.acceptFeedbackJobs(workspace); live {
				env.checkDueFixes(workspace, candidate.EnvironmentID, []string{candidate.Key})
			}
		}
		return nil
	}
}
