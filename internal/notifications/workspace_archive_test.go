package notifications

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// archiveSwitch is the stored state of the workspaces of one test.
type archiveSwitch struct {
	archived map[string]bool
	err      error
}

func (a *archiveSwitch) open(_ context.Context, workspace string) (bool, error) {
	return !a.archived[workspace], a.err
}

// An event of an archived workspace reaches no recipient read and leaves no
// email and no digest entry. What was committed before stays.
func TestArchiveRouting(t *testing.T) {
	for name, mode := range map[string]string{"immediate": ModeImmediate, "digest": ModeDigest} {
		t.Run(name, func(t *testing.T) {
			st, q := newFakeStore(), &fakeQueue{}
			service, logs := newTestService(st, q)
			state := &archiveSwitch{archived: map[string]bool{}}
			service.Open = state.open
			for _, workspace := range []string{"ws", "live"} {
				st.member(workspace, "op", "op@example.test", core.WorkspaceRoleOperator)
				st.subscribe(workspace, "t1", "op", store.TaskSubscriptionSubscribed)
			}
			st.prefs["op"] = savedPrefs(allModes(mode), ScopeAll, nil)
			routed := func() (calls, stored int) {
				return st.calls, len(q.ofKind("email_send")) + len(st.entries)
			}
			event := func(workspace, occurrence string) Event {
				e := taskApproval(workspace)
				e.Key = TaskEventKey("t1", "plan_approval", occurrence)
				return e
			}
			service.Notify(t.Context(), event("ws", "before"))
			calls, stored := routed()
			if calls == 0 || stored != 1 {
				t.Fatalf("live: store calls=%d stored=%d, want reads and one result", calls, stored)
			}
			state.archived["ws"] = true
			service.Notify(t.Context(), event("ws", "during"))
			if after, kept := routed(); after != calls || kept != stored {
				t.Fatalf("the archived event reached the recipient reader: store calls=%d stored=%d, want %d and %d", after, kept, calls, stored)
			}
			service.Notify(t.Context(), event("live", "during"))
			if _, kept := routed(); kept != stored+1 {
				t.Fatalf("the other workspace stored %d results, want %d", kept, stored+1)
			}
			state.archived["ws"] = false
			service.Notify(t.Context(), event("ws", "after"))
			if _, kept := routed(); kept != stored+2 {
				t.Fatalf("after the restore %d results, want %d", kept, stored+2)
			}
			before := len(*logs)
			calls, stored = routed()
			state.err = errors.New("state unavailable")
			service.Notify(t.Context(), event("ws", "unreadable"))
			if after, kept := routed(); after != calls || kept != stored || len(*logs) != before+1 {
				t.Fatalf("unreadable state: store calls=%d stored=%d lines=%d, want no routing and one line", after, kept, len(*logs)-before)
			}
		})
	}
}

// A digest leaves out the entries of an archived workspace before it reads
// their subjects, and marks them delivered as every other entry it leaves out.
// The person's role still answers yes, so only the state can hide them.
func TestArchiveMixedDigest(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	type run struct {
		*digestFixture
		state    *archiveSwitch
		subjects []string
	}
	prepare := func(t *testing.T) *run {
		r := &run{digestFixture: newDigestFixture(t), state: &archiveSwitch{archived: map[string]bool{"beta": true}}}
		r.entry("concealed-report", "beta", CategoryFeedback, SubjectFeedbackReport, "rpt-concealed", due)
		r.entry("concealed-done", "beta", CategoryCompletions, SubjectTask, "t-concealed", due)
		r.open["rpt-concealed"], r.open["DEC-shown"] = true, true
		read := r.service.Subjects
		r.service.Subjects = func(ctx context.Context, entry store.NotificationDigestEntry) (SubjectStatus, error) {
			r.subjects = append(r.subjects, entry.SubjectID)
			return read(ctx, entry)
		}
		r.service.Open = r.state.open
		return r
	}
	t.Run("mixed", func(t *testing.T) {
		r := prepare(t)
		r.entry("shown", "alpha", CategoryProposals, SubjectDecision, "DEC-shown", due)
		if err := r.service.FlushDigest(t.Context(), "alpha", r.args("alpha")); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.subjects, []string{"DEC-shown"}) {
			t.Fatalf("subjects read=%v, want only the live one", r.subjects)
		}
		jobs := r.q.ofKind("email_send")
		if len(jobs) != 1 {
			t.Fatalf("digest emails=%d, want 1", len(jobs))
		}
		email := jobs[0].args.(queue.EmailSendArgs)
		if !slices.Equal(email.RecipientWorkspaceIDs, []string{"alpha"}) {
			t.Fatalf("the email names %v, want alpha", email.RecipientWorkspaceIDs)
		}
		for part, text := range map[string]string{"subject": email.Subject, "text": email.Text, "HTML": email.HTML} {
			if strings.Contains(text, "concealed") || strings.Contains(text, "beta") {
				t.Fatalf("the %s shows the archived workspace: %s", part, text)
			}
		}
		for _, text := range []string{email.Text, email.HTML} {
			if !strings.Contains(text, "Title shown") || !strings.Contains(text, "/w/alpha/tasks/DEC-shown") {
				t.Fatalf("the email lacks the live entry or its link: %s", text)
			}
		}
		if got := r.delivered(); len(got) != 3 {
			t.Fatalf("delivered=%v, want every due entry marked", got)
		}
		// The restore brings no marked entry back.
		r.state.archived["beta"] = false
		if err := r.service.FlushDigest(t.Context(), "alpha", r.args("alpha")); err != nil || len(r.q.ofKind("email_send")) != 1 {
			t.Fatalf("a flush after the restore: err=%v emails=%d, want no second email", err, len(r.q.ofKind("email_send")))
		}
	})
	t.Run("all hidden", func(t *testing.T) {
		r := prepare(t)
		if err := r.service.FlushDigest(t.Context(), "alpha", r.args("alpha")); err != nil {
			t.Fatal(err)
		}
		if len(r.q.ofKind("email_send")) != 0 || len(r.subjects) != 0 || len(r.delivered()) != 2 {
			t.Fatalf("emails=%d subjects=%v delivered=%v, want no email, no subject read, and both marked", len(r.q.ofKind("email_send")), r.subjects, r.delivered())
		}
	})
	t.Run("unreadable state", func(t *testing.T) {
		r := prepare(t)
		r.state.err = errors.New("state unavailable")
		if err := r.service.FlushDigest(t.Context(), "alpha", r.args("alpha")); !errors.Is(err, errDigestRead) {
			t.Fatalf("err=%v, want the retry error", err)
		}
		if len(r.delivered()) != 0 || len(r.q.ofKind("email_send")) != 0 {
			t.Fatalf("delivered=%v emails=%d after a failed read, want neither", r.delivered(), len(r.q.ofKind("email_send")))
		}
	})
}
