package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// historyRepairSpy records the start-up repairs in call order. The embedded
// Backend is nil, so any other call panics.
type historyRepairSpy struct {
	store.Backend
	calls    []string
	driftErr map[string]error
	correct  func(ctx context.Context, workspace string) (int, error)
}

func (s *historyRepairSpy) note(ctx context.Context, call string) string {
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.calls = append(s.calls, fmt.Sprintf("%s %s as %s", call, workspace, store.ActorFromContext(ctx).ID))
	return workspace
}

func (s *historyRepairSpy) CloseArchivedSystemDesignDrift(ctx context.Context) error {
	return s.driftErr[s.note(ctx, "drift")]
}

func (s *historyRepairSpy) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	return s.correct(ctx, s.note(ctx, "corrections"))
}

// TestLifecycleCorrectionStartupOrder: each workspace's history check follows
// its drift repair, under the same workspace and actor. A failed repair, and a
// check that never returns before its deadline, are logged with the workspace,
// and every later check still runs.
func TestLifecycleCorrectionStartupOrder(t *testing.T) {
	// A corrupt ID that has the form of a credential is logged redacted.
	corruptTaskID := "ghp_" + strings.Repeat("aB3", 12)
	shownTaskID, _ := redact.New(nil).Redact(corruptTaskID)
	if shownTaskID == corruptTaskID {
		t.Fatal("the fixture ID does not have the form of a credential")
	}
	for _, c := range []struct {
		name    string
		timeout time.Duration
		correct func(context.Context, string) (int, error)
		failure string
	}{
		{"error", time.Minute, func(_ context.Context, workspace string) (int, error) {
			if workspace == "one" {
				return 0, errors.New("task " + corruptTaskID + " not found")
			}
			return 2, nil
		}, "task " + shownTaskID + " not found"},
		{"deadline", time.Millisecond, func(ctx context.Context, workspace string) (int, error) {
			if workspace == "one" {
				if _, bounded := ctx.Deadline(); !bounded {
					return 0, errors.New("the check has no deadline")
				}
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return 2, nil
		}, context.DeadlineExceeded.Error()},
	} {
		t.Run(c.name, func(t *testing.T) {
			spy := &historyRepairSpy{driftErr: map[string]error{"one": errors.New("drift failed")}, correct: c.correct}
			var logs []string
			repairWorkspaceHistories(t.Context(), spy, []string{"one", "two"}, c.timeout, func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			})
			if want := []string{"drift one as startup-check", "corrections one as startup-check", "drift two as startup-check", "corrections two as startup-check"}; !slices.Equal(spy.calls, want) {
				t.Fatalf("calls=%q, want %q", spy.calls, want)
			}
			if want := []string{
				"close archived system design drift workspace=one: drift failed",
				"record task history corrections workspace=one: " + c.failure,
				"recorded 2 task history correction(s) workspace=two",
			}; !slices.Equal(logs, want) {
				t.Fatalf("logs=%q, want %q", logs, want)
			}
		})
	}
}
