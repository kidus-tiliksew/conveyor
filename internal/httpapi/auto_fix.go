package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// RunAutomaticFixes is the system intake of automatic fixes for the context's
// workspace. The order clock calls it, so a queued fix survives a restart and
// needs no request. It counts the fixes that failed, and then files the fix tasks
// that are due. It returns how many reports it changed.
//
// It is the only code that turns a report into a task. The report routes store
// what a watcher sent, and dispatch and the gates read the task's frozen policy
// and never the report.
func (s *Server) RunAutomaticFixes(ctx context.Context, now time.Time) (int, error) {
	backend, ok := s.Store.(store.AutoFixStore)
	workspace, bound := store.WorkspaceFromContext(ctx)
	if !ok || !bound || s.ConfigStore == nil || s.ConfigProvider == nil {
		return 0, nil
	}
	changed := 0
	var errs []error
	ended, err := backend.ListEndedAutoFixReports(ctx, store.AutoFixPageLimit)
	if err != nil {
		return 0, fmt.Errorf("list ended automatic fixes: %w", err)
	}
	for _, reportID := range ended {
		settled, err := backend.SettleAutoFixes(ctx, reportID, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("settle the automatic fixes of report %s: %w", reportID, err))
		} else if settled {
			changed++
		}
	}
	due, err := backend.ListDueAutoFixes(ctx, now, store.AutoFixPageLimit)
	if err != nil {
		return changed, errors.Join(append(errs, fmt.Errorf("list due automatic fixes: %w", err))...)
	}
	for _, candidate := range due {
		// A workspace that is archived during the pass files nothing more.
		if refused := store.CheckWorkspaceRun(ctx); refused != nil {
			return changed, refused
		}
		filed, err := s.fileAutomaticFix(ctx, backend, workspace, candidate, now)
		if filed {
			changed++
		}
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
	if len(errs) == 0 && (len(ended) >= store.AutoFixPageLimit || len(due) >= store.AutoFixPageLimit) {
		if notifier, ok := s.Store.(interface{ Changes() *changes.Hub }); ok {
			notifier.Changes().Publish(changes.Notice{Workspace: workspace, Kind: changes.Deadline, At: time.Now().UTC()})
		}
	}
	return changed, errors.Join(errs...)
}

// fileAutomaticFix files one due request. A settings change between the read of
// the settings and the filing is read again once.
func (s *Server) fileAutomaticFix(ctx context.Context, backend store.AutoFixStore, workspace string, candidate store.AutoFixCandidate, now time.Time) (bool, error) {
	for attempt := 0; ; attempt++ {
		// The version is read first. When the filing then finds the same version,
		// these settings are the stored ones.
		authority, err := s.interviewBuildAuthority(ctx)
		if err != nil {
			return false, err
		}
		task, err := store.NewAutoFixTask(authority.Settings, workspace, candidate, now)
		if err != nil {
			return false, err
		}
		result, err := backend.FileAutoFix(ctx, store.AutoFixFiling{ReportID: candidate.ReportID, Occurrence: candidate.Occurrence, ConfigVersion: authority.ConfigVersion, Task: task, Now: now})
		if errors.Is(err, store.ErrAutoFixSettingsChanged) && attempt == 0 {
			continue
		}
		if err != nil {
			return false, err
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
			return false, nil
		}
		return result == store.AutoFixResultFiled || result == store.AutoFixResultDiscarded, nil
	}
}
