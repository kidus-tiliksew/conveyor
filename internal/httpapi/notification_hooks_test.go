package httpapi

// REST writers notify after their write returns, through the requester-free
// recipients read on the volatile backend (component-operator-notifications,
// Category mapping, invariants 5, 11, 13, and 14). A report ingest notifies
// each report it created and no report it updated; a reply-link message
// notifies by its report ID; a decision and a requirement proposal notify
// the people who confirm documents, never the person who proposed it.
// Failure messages print fixed labels and counts.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type hookJob struct {
	kind, key string
}

type hookRecorder struct {
	mu   sync.Mutex
	jobs []hookJob
}

func (r *hookRecorder) enqueue(_ context.Context, _, kind, key string, _ any, _ int, _, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = append(r.jobs, hookJob{kind: kind, key: key})
	return true, nil
}

func (r *hookRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs)
}

func hookNotifier(st store.Backend) (*notifications.Router, *hookRecorder) {
	recorder := &hookRecorder{}
	now := func() time.Time { return time.Now().UTC() }
	return &notifications.Router{
		Store: st, Identities: st, MailEnabled: true, PublicURL: "https://conveyor.example.test",
		Enqueue: recorder.enqueue, Tasks: notifications.StoreTaskStates(st, nil), Now: now,
		Logf: func(string, ...any) {},
	}, recorder
}

// pendingDigestEntries returns every pending digest entry of the members of
// alpha, keyed by user ID.
func pendingDigestEntries(t *testing.T, st store.Backend, ctx context.Context) map[string][]store.NotificationDigestEntry {
	t.Helper()
	members, err := st.ListNotificationRecipients(ctx, "alpha")
	if err != nil {
		t.Fatal("recipient read failed")
	}
	out := map[string][]store.NotificationDigestEntry{}
	for _, member := range members {
		entries, err := st.ListDueNotificationDigestEntries(ctx, member.UserID, time.Now().Add(48*time.Hour))
		if err != nil {
			t.Fatal("digest read failed")
		}
		out[member.UserID] = entries
	}
	return out
}

func entriesWith(entries map[string][]store.NotificationDigestEntry, part string) int {
	n := 0
	for _, list := range entries {
		for _, entry := range list {
			if strings.Contains(entry.SourceEventKey, part) {
				n++
			}
		}
	}
	return n
}

func TestNotificationHookReportIngestNotifiesCreatedReportsOnly(t *testing.T) {
	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	h.server.Notifier = notifier
	h.acceptReport(reportBody(reportEntryJSON("hook-first")))
	report := h.reportByKey("hook-first")
	entries := pendingDigestEntries(t, h.st, h.ctx)
	created := entriesWith(entries, ":feedback_report:"+report.ID)
	if created == 0 || created != recorder.count() {
		t.Fatalf("feedback digest entries = %d, digest jobs = %d, want one per operator", created, recorder.count())
	}
	// A second request for the same key updates the report: nothing new.
	h.acceptReport(reportBody(reportEntryJSON("hook-first")))
	if again := entriesWith(pendingDigestEntries(t, h.st, h.ctx), ":feedback_report:"); again != created || recorder.count() != created {
		t.Fatalf("an updated report notified again (%d entries)", again)
	}
	// A request with an update and a new report notifies only the new one.
	h.acceptReport(reportBody(reportEntryJSON("hook-first"), reportEntryJSON("hook-second")))
	second := h.reportByKey("hook-second")
	after := pendingDigestEntries(t, h.st, h.ctx)
	if entriesWith(after, ":feedback_report:"+second.ID) != created || entriesWith(after, ":feedback_report:") != 2*created {
		t.Fatalf("a mixed request did not notify exactly its new report")
	}
	for _, list := range after {
		for _, entry := range list {
			if strings.Contains(entry.Title+entry.Summary, "Request failed") {
				t.Fatal("a digest entry copied the report text")
			}
		}
	}
}

func TestNotificationHookProposalsSuppressTheProposer(t *testing.T) {
	h := newEnvironmentHarness(t)
	notifier, _ := hookNotifier(h.st)
	h.server.Notifier = notifier
	operator, err := h.st.VerifyPersonalAccessToken(h.ctx, h.manager())
	if err != nil {
		t.Fatal("token read failed")
	}
	// A maintainer proposes a decision: the operator, who confirms
	// documents, gets it in the digest by the unsaved default.
	maintainer := h.tokens[core.WorkspaceRoleMaintainer]
	if response := h.do(maintainer, http.MethodPost, "/v1/decisions", `{"statement":"Keep one queue.","context":"Two queues drift.","alternatives_rejected":"Two queues."}`); response.Code != http.StatusCreated {
		t.Fatalf("decision status=%d", response.Code)
	}
	// The operator proposes a requirement: the operator is the actor and
	// gets nothing.
	if response := h.do(h.manager(), http.MethodPost, "/v1/requirements", `{"id":"req-hook","title":"Hook requirement","content":"# Hook\n\n`+"```conveyor:requirements\\n- id: REQ-1\\n  statement: A proposal notifies.\\n```"+`"}`); response.Code != http.StatusCreated {
		t.Fatalf("requirement status=%d", response.Code)
	}
	entries := pendingDigestEntries(t, h.st, h.ctx)
	mine := map[string][]store.NotificationDigestEntry{operator.ID: entries[operator.ID]}
	if entriesWith(mine, ":decision:DEC-") != 1 || entriesWith(mine, ":requirement:req-hook:v1") != 0 {
		t.Fatalf("operator proposal entries: decisions=%d requirements=%d, want 1 and 0", entriesWith(mine, ":decision:DEC-"), entriesWith(mine, ":requirement:req-hook:v1"))
	}
	members, _ := h.st.ListNotificationRecipients(h.ctx, "alpha")
	for _, member := range members {
		if member.UserID == operator.ID {
			continue
		}
		if got := len(entries[member.UserID]); got != 0 {
			t.Errorf("role %s without confirm_documents got %d proposal entries", member.Role, got)
		}
	}
	for _, entry := range entries[operator.ID] {
		if entry.TargetPath != "/w/alpha/inbox?band=decisions&selected=decision%3ADEC-1" || entry.Category != notifications.CategoryProposals {
			t.Fatalf("decision entry does not link to its Inbox row")
		}
	}
}

func TestNotificationHookReplyLinkMessage(t *testing.T) {
	h := newReplyPublicHarness(t, 0, roomy)
	notifier, _ := hookNotifier(h.st)
	h.server.Notifier = notifier
	requireReplyStatus(t, "message", h.send(h.link.Value, "", "The checkout page shows an error."), http.StatusAccepted)
	entries := pendingDigestEntries(t, h.st, h.ctx)
	got := entriesWith(entries, ":feedback_report:rpt-")
	if got == 0 {
		t.Fatal("a reply-link message notified nobody")
	}
	for _, list := range entries {
		for _, entry := range list {
			if strings.Contains(entry.SourceEventKey+entry.Title+entry.Summary+entry.TargetPath, h.link.Value) || strings.Contains(entry.Title+entry.Summary, "checkout page") {
				t.Fatal("a digest entry holds the link secret or the message text")
			}
		}
	}
}

func TestNotificationHookDisabledMailReadsNothing(t *testing.T) {
	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	notifier.MailEnabled = false
	h.server.Notifier = notifier
	h.acceptReport(reportBody(reportEntryJSON("quiet")))
	if recorder.count() != 0 || entriesWith(pendingDigestEntries(t, h.st, h.ctx), ":feedback_report:") != 0 {
		t.Fatal("disabled mail recorded a notification")
	}
}

// intakeRouting serves one operator, "op", who is not the intake's actor.
// "op" saved the operator's role defaults with the all task scope.
//
// Temporary until the routing task 261210-9663d9 lands: the unsaved task
// scope is subscribed (req-operator-notifications AC-1.2), and routing still
// filters subscribed by the assignee, so an unsaved "op" would receive the
// plan approval only for a task assigned to "op". The intake task has no
// assignee.
type intakeRouting struct{ store.NotificationStore }

func (intakeRouting) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{Version: 1, Categories: notifications.DefaultCategories(true, true), DefaultTaskScope: notifications.ScopeAll,
		DigestCadence: notifications.CadenceDaily, DigestUTCHour: 9, WorkspaceTaskScopes: map[string]string{}}, nil
}
func (intakeRouting) ListNotificationRecipients(context.Context, string) ([]store.NotificationRecipient, error) {
	return []store.NotificationRecipient{{UserID: "op", Email: "op@example.test", Role: core.WorkspaceRoleOperator}}, nil
}
func (intakeRouting) GetCallerIdentity(context.Context, string, string) (core.CallerIdentity, error) {
	return core.CallerIdentity{ID: "op", Role: core.WorkspaceRoleOperator}, nil
}
func (intakeRouting) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	return core.Workspace{ID: id, Name: id}, nil
}

func TestNotificationHookIntakeWithPlanOpensPlanApprovalAtTriage(t *testing.T) {
	f := newSessionIntakeFixture(t)
	recorder := &hookRecorder{}
	now := func() time.Time { return time.Now().UTC() }
	f.server.Notifier = &notifications.Router{
		Store: intakeRouting{}, Identities: intakeRouting{}, MailEnabled: true, Enqueue: recorder.enqueue,
		Tasks: notifications.StoreTaskStates(f.store, nil), Now: now, Logf: func(string, ...any) {},
	}
	taskops.InstallWatch(f.server.Notifier.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
	maintainer := humanIntakeToken(core.WorkspaceRoleMaintainer)
	pending := f.postTaskJSON(t, maintainer, intakeFields(map[string]any{"plan": intakeTestPlan, "plan_approved": false}))
	if pending.status != http.StatusCreated || pending.task.PlanState != core.PlanAwaitingApproval {
		t.Fatalf("intake with a plan status=%d", pending.status)
	}
	// The created task is queued for triage: no reason in a category yet.
	if recorder.count() != 0 {
		t.Fatalf("a queued intake sent %d emails", recorder.count())
	}
	// Triage proceeds through the command plane and opens the plan gate.
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("triage")), "alpha")
	plane := taskops.New(f.store.(taskops.Backend))
	if _, err := plane.Perform(ctx, pending.task.ID, taskops.Command{Kind: core.TaskDispatchStart}); err != nil {
		t.Fatalf("dispatch start failed: %v", err)
	}
	if _, err := plane.Perform(ctx, pending.task.ID, taskops.Command{Kind: core.TaskStageAdvance, TriageProceed: true, ProjectStages: true}); err != nil {
		t.Fatalf("triage proceed failed: %v", err)
	}
	if recorder.count() != 1 || !strings.Contains(recorder.jobs[0].key, ":task:"+pending.task.ID+":plan_approval:event-") {
		t.Fatalf("the plan gate sent %d emails, want one plan_approval", recorder.count())
	}
}
