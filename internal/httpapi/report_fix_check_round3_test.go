package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// TestFeedbackFixCheckTimesFollowTheirOwnEvents covers review round 2: each
// time the fix check stores is read when its own event happens. The job
// clock moves 20 seconds during a forge read. The claim's next attempt
// counts from the claim; the saved reason's time is read after the outcome
// exists, so the reason is kept for its full interval from the save; and a
// retry time GitHub states is used as stated when it is later.
func TestFeedbackFixCheckTimesFollowTheirOwnEvents(t *testing.T) {
	const moved = 20 * time.Second
	cases := []struct {
		name string
		// retry is GitHub's stated retry time after the claim, or zero.
		retry time.Duration
		// keptFromSave is how long after the save the reason is kept.
		keptFromSave func(retryAt time.Time, savedAt time.Time) time.Time
	}{
		{name: "a forge failure is kept ten minutes from the save", keptFromSave: func(_, savedAt time.Time) time.Time {
			return savedAt.Add(store.FeedbackFixForgeReasonKeep)
		}},
		{name: "a retry time between the claim's and the save's ten minutes counts from the save", retry: store.FeedbackFixForgeReasonKeep + 10*time.Second, keptFromSave: func(_, savedAt time.Time) time.Time {
			return savedAt.Add(store.FeedbackFixForgeReasonKeep)
		}},
		{name: "a later retry time from GitHub is used as stated", retry: 30 * time.Minute, keptFromSave: func(retryAt, _ time.Time) time.Time {
			return store.EnvironmentTime(retryAt).Add(time.Microsecond)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFixHarness(t)
			pending := h.fixReport("crash", h.fixTask("acme/app", fixMerge), nil)
			claimedAt := h.clock()
			var retryAt time.Time
			failure := github.StatusError(http.StatusBadGateway, errors.New("bad gateway"))
			if c.retry > 0 {
				retryAt = claimedAt.Add(c.retry).Add(123 * time.Nanosecond)
				failure = &github.Error{Category: github.ForgeStatus, RetryAt: retryAt, Err: errors.New("slow down")}
			}
			h.fix.readErrors["acme/app"] = failure
			// The forge read takes 20 seconds of job clock.
			h.fix.afterRead = func(string, string) { h.advance(moved) }
			report := h.check(pending)
			entries := fixEntries(report)
			if len(entries) != 1 || entries[0].Reason != string(github.ForgeStatus) {
				t.Fatalf("entries=%+v", entries)
			}
			savedAt := claimedAt.Add(moved)
			if entries[0].At.Before(store.EnvironmentTime(savedAt)) || !entries[0].At.Before(savedAt.Add(time.Second)) {
				t.Fatalf("saved at %v, want the save's time from %v, not the claim's %v", entries[0].At, savedAt, claimedAt)
			}
			until, _ := store.FeedbackFixKeptUntil(entries[0])
			if want := c.keptFromSave(retryAt, entries[0].At); !until.Equal(want) {
				t.Fatalf("kept until %v, want %v", until, want)
			}
			if until.Before(savedAt.Add(store.FeedbackFixForgeReasonKeep)) {
				t.Fatalf("kept until %v, earlier than ten minutes after the save at %v", until, savedAt)
			}
			// The reason holds 1 ns before it is dropped, measured from the
			// save, and the check is due again at the drop.
			stored := h.reportByKey("crash")
			if _, kept := store.FeedbackFixLookup(stored, fixMerge, until.Add(-time.Nanosecond)); !kept {
				t.Fatal("the reason was dropped before its full interval from the save")
			}
			if store.FeedbackFixCheckDue(stored, fixMerge, until.Add(-time.Nanosecond)) || !store.FeedbackFixCheckDue(stored, fixMerge, until) {
				t.Fatalf("due around %v is wrong", until)
			}
			// The next attempt counts from the claim, before the forge read.
			next := store.FeedbackFixCheckNextAttempt(claimedAt)
			if stored.FixCheckNextAttemptAt == nil || stored.FixCheckNextAttemptAt.Before(next) || !stored.FixCheckNextAttemptAt.Before(claimedAt.Add(time.Minute+time.Second)) {
				t.Fatalf("next attempt=%v, want a minute from the claim at %v", stored.FixCheckNextAttemptAt, claimedAt)
			}
		})
	}
}

// arrivalStore moves the harness clock while the report route checks the
// repositories, a step between the request's arrival and its store write.
type arrivalStore struct {
	store.Backend
	during func()
}

func (s *arrivalStore) CheckFeedbackReportRepositories(ctx context.Context, batch store.FeedbackReportBatch) error {
	s.during()
	return s.Backend.CheckFeedbackReportRepositories(ctx, batch)
}

// TestFeedbackReportArrivalReadWhenStored proves that the time the latest
// entry arrived is read when the entry is stored: the clock moves 20 seconds
// between the request's arrival and the store write, and the stored time
// follows the write, while the arrival still dates the report's other times.
func TestFeedbackReportArrivalReadWhenStored(t *testing.T) {
	h := newFixHarness(t)
	const moved = 20 * time.Second
	h.server.Store = &arrivalStore{Backend: h.st, during: func() { h.advance(moved) }}
	h.advance(feedbackSignalWindow)
	arrived := h.clock()
	response := h.sendReport(h.key.Value, reportBody(reportEntryJSON("crash", `"repository":"app","commit":"abcdef0"`)))
	var answer map[string]time.Time
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &answer) != nil || !answer["accepted_at"].Equal(store.EnvironmentTime(arrived)) {
		t.Fatalf("report status=%d body=%s, want 202 accepted at the arrival %v", response.Code, response.Body, arrived)
	}
	h.settle()
	report := h.reportByKey("crash")
	storedFrom := arrived.Add(moved)
	if report.LatestArrivedAt == nil || report.LatestArrivedAt.Before(store.EnvironmentTime(storedFrom)) || !report.LatestArrivedAt.Before(storedFrom.Add(time.Second)) {
		t.Fatalf("latest arrival=%v, want the store write's time from %v, not the arrival %v", report.LatestArrivedAt, storedFrom, arrived)
	}
	if !report.CreatedAt.Equal(store.EnvironmentTime(arrived)) || !report.LastSeen.Equal(store.EnvironmentTime(arrived)) {
		t.Fatalf("created_at=%v last_seen=%v, want the arrival %v", report.CreatedAt, report.LastSeen, arrived)
	}
}
