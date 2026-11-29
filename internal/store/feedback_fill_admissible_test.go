package store

import (
	"testing"
	"time"
)

// TestFeedbackFillAdmissibleBoundaries holds the fill's admission decision
// to its exact boundaries on the admission time every backend reads after
// it takes the workspace's admission lock (component-production-feedback
// invariant 8): the 10-minute limit admits at exactly 10 minutes after the
// last attempt, GitHub's retry time admits at exactly that time, and the
// workspace's allowance admits the 60th request and refuses the 61st.
func TestFeedbackFillAdmissibleBoundaries(t *testing.T) {
	last := time.Date(2026, 11, 29, 12, 0, 30, 0, time.UTC)
	retryAt := last.Add(25 * time.Minute)
	for _, tc := range []struct {
		name      string
		now       time.Time
		attempted bool
		retryAt   time.Time
		used      int
		want      bool
	}{
		{name: "never tried", now: last, want: true},
		{name: "1 ns before 10 minutes", now: last.Add(FeedbackResolutionRetry - time.Nanosecond), attempted: true, want: false},
		{name: "exactly 10 minutes", now: last.Add(FeedbackResolutionRetry), attempted: true, want: true},
		{name: "1 ns before GitHub's retry time", now: retryAt.Add(-time.Nanosecond), attempted: true, retryAt: retryAt, want: false},
		{name: "exactly GitHub's retry time", now: retryAt, attempted: true, retryAt: retryAt, want: true},
		{name: "59 requests in the minute", now: last, used: FeedbackComparisonsPerMinute - 1, want: true},
		{name: "60 requests in the minute", now: last, used: FeedbackComparisonsPerMinute, want: false},
	} {
		if got := FeedbackFillAdmissible(tc.now, tc.attempted, last, tc.retryAt, tc.used); got != tc.want {
			t.Errorf("%s: admissible=%v, want %v", tc.name, got, tc.want)
		}
	}
}
