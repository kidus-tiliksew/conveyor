package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Event is one committed workspace occurrence that can notify people
// (component-operator-notifications invariants 13 and 14). The code that
// commits the triggering change builds it from the committed identifiers in
// its own write result and passes it to Notify after the commit returns.
//
// Key is the stable occurrence key inside the workspace: the source type,
// the subject, and the committed identifier of what opened the occurrence,
// such as "task:<task>:<reason>:<event id>". It never holds a clock reading
// or a request ID, so a hook that runs again for the same occurrence builds
// the same key. ActorUserID is the recorded person who made the change, or
// empty when a system actor, a link, or a provider made it. For a task
// category, SubjectID is the task, whose subscriptions routing reads.
// TargetPath is the subject's path relative to the public URL, built by
// trusted code.
//
// station, set only on a task event, returns the task's belt station from
// the task state read that built the event (TaskState.station); an empty
// station is no belt. Notify calls it at most once, and only when an
// immediate email renders (component-operator-notifications invariants 11
// and 15).
type Event struct {
	WorkspaceID string
	Key         string
	ActorUserID string
	Category    string
	SubjectType string
	SubjectID   string
	Title       string
	Summary     string
	TargetPath  string
	station     func(ctx context.Context) (string, error)
	// audience, set only on a Forum event, names the people the post can
	// notify: its resolved mentions and, for a comment, the thread's
	// subscribers. A recipient outside it is skipped before any preference
	// read (component-operator-notifications v5 invariant 19). Nil routes
	// to every member, as for every other category.
	audience map[string]bool
	// feedback, set only on a feedback event built from a report that was
	// read, holds what the subject line names of the report: the kind and
	// the environment's name of a watcher's report, or that it is a reply
	// message (component-operator-notifications v6 invariant 20). Nil is
	// the fixed copy of a report that could not be read.
	feedback *feedbackSubject
}

// feedbackSubject is what the subject line of an immediate feedback email
// names besides the event's title: the lower-case kind word and the
// environment's name, each one clean line, or that the report is a reply
// message, whose subject holds no text of the message.
type feedbackSubject struct {
	reply             bool
	kind, environment string
}

// Subject types that digest pruning reads (invariant 9).
const (
	SubjectTask           = "task"
	SubjectRequirement    = "requirement"
	SubjectSystemDesign   = "system_design"
	SubjectDecision       = "decision"
	SubjectDrift          = "drift"
	SubjectFeedbackReport = "feedback_report"
	// SubjectForumThread is a Forum post's thread. Digest pruning never
	// reads it: forum entries are informational (invariant 9).
	SubjectForumThread = "forum_thread"
)

// IdentityReader is the fresh account and membership read of routing's
// send check (invariant 7): store.Backend satisfies it. GetCallerIdentity
// with an empty workspace answers an active account; with a workspace it also
// joins the person's current role there, and answers store.ErrNotFound for a
// deactivated account or a removed member.
type IdentityReader interface {
	GetCallerIdentity(ctx context.Context, userID, workspaceID string) (core.CallerIdentity, error)
	GetWorkspace(ctx context.Context, id string) (core.Workspace, error)
}

// EnqueueFunc is logqueue.EnqueueAt bound to the process's event log. A zero
// scheduledAt makes the job available at once.
type EnqueueFunc func(ctx context.Context, workspace, kind, key string, args any, maxAttempts int, now, scheduledAt time.Time) (bool, error)

// SubjectCheck reports whether the action of an action-required digest entry
// still stands: the task still waits on the same reason, the proposal is
// still pending, the drift record is still open, or the report is still
// open. A read error is returned as an error, never as a closed subject
// (invariant 9). For an open feedback report it also returns the row's copy
// from the same read (invariant 20).
type SubjectCheck func(ctx context.Context, entry store.NotificationDigestEntry) (SubjectStatus, error)

// SubjectStatus is the answer of a SubjectCheck. Open reports whether the
// entry's action still stands. Feedback is set only for an open feedback
// report: the row's copy at the flush, from the read that decided Open.
type SubjectStatus struct {
	Open     bool
	Feedback *FeedbackRow
}

// FeedbackRow is a feedback digest row's copy at the flush: the report's
// stored summary as Title and the line under it as Summary, with the count
// the report holds at the read (component-operator-notifications v6
// invariant 20). When a name read failed, Title and Summary are the fixed
// copy and Failed names the field: environment_name, crate_name, or
// report. EnvironmentID is the report's environment, for the log line.
type FeedbackRow struct {
	Title, Summary string
	Failed         string
	EnvironmentID  string
}

// Router routes committed workspace events to people and flushes scheduled
// digests (req-operator-notifications REQ-2, REQ-3;
// component-operator-notifications invariants 5 to 14). It is this task's
// own type, so the preference service in preferences.go stays as the
// preference task shipped it.
//
//   - Store holds preferences, digest entries, and the recipients read.
//   - Identities reads accounts, memberships, and workspace names.
//   - MailEnabled is true when the process has an outbound mail sender.
//     False skips routing before any store call (invariant 11; AC-2.4).
//   - PublicURL is CONVEYOR_PUBLIC_URL. Empty omits every link (invariant 12).
//   - Enqueue is logqueue.EnqueueAt on the process's event log.
//   - Subjects checks action-required digest entries at flush time.
//   - Tasks reads a task's state and live occurrence for the task hook.
//   - ForumSubscriptions keeps Forum thread subscriptions. AfterForumPost
//     records the automatic ones with mail disabled too, and reads a
//     thread's subscribers for a comment's mail (invariants 18 and 19).
//   - Now is the injected UTC clock; nil reads time.Now.
//
// A nil *Router, or one with mail disabled, routes nothing.
type Router struct {
	Store              store.NotificationStore
	ForumSubscriptions store.ForumSubscriptionStore
	Identities         IdentityReader
	MailEnabled        bool
	PublicURL          string
	Enqueue            EnqueueFunc
	Subjects           SubjectCheck
	Tasks              TaskStateReader
	// Open reads whether a workspace may do background work now. An archived
	// workspace routes no event and shows no digest entry. Nil means that
	// every workspace may.
	Open func(ctx context.Context, workspaceID string) (bool, error)
	Now  func() time.Time
	Logf func(format string, args ...any)
}

func (s *Router) open(ctx context.Context, workspaceID string) (bool, error) {
	if s.Open == nil {
		return true, nil
	}
	return s.Open(ctx, workspaceID)
}

// Enabled reports whether the service routes events: it is wired and the
// process has a mail sender (invariant 11).
func (s *Router) Enabled() bool { return s.enabled() }

func (s *Router) enabled() bool {
	return s != nil && s.MailEnabled && s.Store != nil && s.Identities != nil && s.Enqueue != nil
}

func (s *Router) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Router) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// logText is an error's text through the shared redaction, bounded, so a log
// line never carries a credential (DEC-105(1)).
func logText(err error) string {
	logged, _ := redact.New(nil).Redact(err.Error())
	const limit = 512
	if len(logged) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(logged[cut]) {
			cut--
		}
		logged = logged[:cut]
	}
	return logged
}

// errorField is the " error=..." part of a failure line: the error's text
// through logText. A feedback write or enqueue logs no error text, because
// the failed value can hold report text, which no log line holds
// (component-operator-notifications v6 invariant 20). The line still names
// the workspace and the category.
func errorField(category string, err error) string {
	if category == CategoryFeedback {
		return ""
	}
	return " error=" + strconv.Quote(logText(err))
}

// occurrenceKey is the workspace-qualified source event key. A key longer
// than the stored bound is replaced by its digest, which stays stable.
func occurrenceKey(workspaceID, key string) string {
	full := workspaceID + ":" + key
	if len(full) <= store.MaxNotificationSourceEventKeyBytes && !strings.ContainsRune(full, 0) {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// immediateKey is the email_send key of an immediate email:
// notif:<workspace>:<event_key>:<user_id> (invariant 8).
func immediateKey(workspaceID, key, userID string) string {
	return "notif:" + workspaceID + ":" + key + ":" + userID
}

// Notify routes one committed event. It returns nothing: every failure is
// logged and never reaches the write that committed the event (invariant 11;
// AC-2.4). Under a routing barrier (HoldRouting) it routes when the barrier
// is released.
//
// A task category event reads its task's subscriptions once, whatever the
// number of recipients, and a failed read abandons the event: nobody is
// notified of it, and the write that committed it is not affected
// (component-operator-notifications invariants 6 and 11). A workspace
// category event reads no subscription (req-operator-notifications AC-3.2).
func (s *Router) Notify(ctx context.Context, e Event) {
	if !s.enabled() {
		return
	}
	if deferRouting(ctx, func() { s.Notify(context.WithoutCancel(ctx), e) }) {
		return
	}
	// The event is committed: routing keeps the caller's values but not its
	// cancellation, so a caller that ends early does not drop the routing.
	s.deliverProtected(context.WithoutCancel(ctx), e)
}

// notifyFeedback routes one committed feedback event under ctx without
// stripping ctx's deadline or cancellation, while keeping panic containment
// and HoldRouting support intact.
func (s *Router) notifyFeedback(ctx context.Context, e Event) {
	if !s.enabled() {
		return
	}
	if deferRouting(ctx, func() { s.deliverProtected(ctx, e) }) {
		return
	}
	s.deliverProtected(ctx, e)
}

// deliverProtected runs deliver under panic recovery so a routing fault never
// reaches the caller's write path or crashes a background worker.
func (s *Router) deliverProtected(ctx context.Context, e Event) {
	if !s.enabled() {
		return
	}
	defer func() {
		// A routing fault must never reach the caller's write path.
		if recovered := recover(); recovered != nil {
			s.logf("notification not routed: routing stopped on an internal fault. workspace=%s category=%s", e.WorkspaceID, e.Category)
		}
	}()
	s.deliver(ctx, e)
}

// deliver routes one committed event under ctx, which the caller has
// already detached from its request. It checks the event, reads the
// recipients once, and records each recipient's email job or digest entry.
//
// A Forum event notifies only its mentions and, for a comment, the thread's
// subscribers (component-operator-notifications v5 invariant 19), so it is
// well formed only with the audience AfterForumPost builds. A Forum event
// with no audience, from Notify or any other caller, is malformed and fails
// closed before any store read: it never reaches the whole workspace.
func (s *Router) deliver(ctx context.Context, e Event) {
	if ctx.Err() != nil {
		return
	}
	if e.WorkspaceID == "" || e.Key == "" || !knownCategory(e.Category) {
		s.logf("notification not routed: the event has no workspace, key, or known category. workspace=%s category=%s", e.WorkspaceID, e.Category)
		return
	}
	if e.Category == CategoryForum && len(e.audience) == 0 {
		s.logf("notification not routed: the Forum event names no audience. workspace=%s category=%s", e.WorkspaceID, e.Category)
		return
	}
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("notifications")), e.WorkspaceID)
	if open, err := s.open(ctx, e.WorkspaceID); err != nil {
		if ctx.Err() == nil {
			s.logf("notification not routed: the workspace state read failed. workspace=%s category=%s%s", e.WorkspaceID, e.Category, errorField(e.Category, err))
		}
		return
	} else if !open {
		return
	}
	recipients, err := s.Store.ListNotificationRecipients(ctx, e.WorkspaceID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.logf("notification not routed: the recipient read failed. workspace=%s category=%s%s", e.WorkspaceID, e.Category, errorField(e.Category, err))
		return
	}
	var subscriptions map[string]string
	if taskScoped(e.Category) && len(recipients) > 0 {
		if ctx.Err() != nil {
			return
		}
		if subscriptions, err = s.taskSubscriptions(ctx, e); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.logf("notification not routed: the task subscription read failed. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
			return
		}
	}
	workspaceName := e.WorkspaceID
	now := s.now()
	nameRead, stationRead := false, false
	var eventBelt *belt
	var rendered renderOnce
	for _, recipient := range recipients {
		if ctx.Err() != nil {
			return
		}
		if e.audience != nil && !e.audience[recipient.UserID] {
			continue
		}
		mode, prefs, ok := s.route(ctx, e, recipient, subscriptions)
		if ctx.Err() != nil {
			return
		}
		if !ok || mode == ModeOff {
			continue
		}
		if !nameRead {
			if ctx.Err() != nil {
				return
			}
			nameRead = true
			workspace, err := s.Identities.GetWorkspace(ctx, e.WorkspaceID)
			if err != nil && ctx.Err() != nil {
				return
			}
			if err == nil && workspace.Name != "" {
				workspaceName = workspace.Name
			}
		}
		if ctx.Err() != nil {
			return
		}
		switch mode {
		case ModeImmediate:
			// The station is read once, for the first immediate email, and
			// every later recipient reuses it. A digest entry reads its
			// station when the digest is sent.
			if !stationRead {
				stationRead = true
				eventBelt = s.eventBelt(ctx, e)
				if ctx.Err() != nil {
					return
				}
			}
			s.enqueueImmediate(ctx, e, workspaceName, eventBelt, &rendered, recipient, now)
		case ModeDigest:
			s.recordDigest(ctx, e, recipient, prefs, now)
		}
	}
}

// taskSubscriptions reads the explicit subscription rows of a task event's
// task and maps each person to the row's state. A row of another task or
// workspace is never used.
func (s *Router) taskSubscriptions(ctx context.Context, e Event) (map[string]string, error) {
	rows, err := s.Store.ListTaskSubscriptions(ctx, e.WorkspaceID, e.SubjectID)
	if err != nil {
		return nil, err
	}
	states := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.WorkspaceID == e.WorkspaceID && row.TaskID == e.SubjectID && row.UserID != "" {
			states[row.UserID] = row.State
		}
	}
	return states, nil
}

// eventBelt returns the belt of an immediate email, or nil when the event
// names no station. A failed station read gives no belt and logs one line
// that holds no title; the email still sends (invariants 11 and 15).
func (s *Router) eventBelt(ctx context.Context, e Event) *belt {
	if e.station == nil {
		return nil
	}
	name, err := e.station(ctx)
	if err != nil {
		s.logf("notification station not shown: the task station read failed, so the email has no belt. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
		return nil
	}
	return newBelt(e.Category, name)
}

// renderOnce renders an event's immediate email at the first immediate
// recipient, and every later recipient of the event reuses it. Nothing in the
// email depends on the recipient, so a feedback email states the count of the
// one read that built the event to every recipient (invariant 20).
type renderOnce struct {
	done    bool
	email   renderedEmail
	failure error
}

func (r *renderOnce) message(e Event, workspaceName, publicURL string, eventBelt *belt) (renderedEmail, error) {
	if !r.done {
		r.done = true
		model := immediateView(e, workspaceName, publicURL)
		model.Belt = eventBelt
		r.email, r.failure = renderImmediate(model)
	}
	return r.email, r.failure
}

func (s *Router) enqueueImmediate(ctx context.Context, e Event, workspaceName string, eventBelt *belt, rendered *renderOnce, recipient store.NotificationRecipient, now time.Time) {
	message, err := rendered.message(e, workspaceName, s.PublicURL, eventBelt)
	if err != nil {
		s.logf("notification not sent: the email did not render. workspace=%s category=%s", e.WorkspaceID, e.Category)
		return
	}
	args := queue.EmailSendArgs{
		WorkspaceID:           e.WorkspaceID,
		IdempotencyKey:        immediateKey(e.WorkspaceID, e.Key, recipient.UserID),
		To:                    recipient.Email,
		Subject:               message.Subject,
		Text:                  message.Text,
		HTML:                  message.HTML,
		RecipientUserID:       recipient.UserID,
		RecipientWorkspaceIDs: []string{e.WorkspaceID},
	}
	if _, err := s.Enqueue(ctx, e.WorkspaceID, args.Kind(), args.UniqueKey(), args, queue.EmailSendMaxAttempts, now, time.Time{}); err != nil {
		if ctx.Err() != nil {
			return
		}
		// Nothing repairs a missed enqueue (invariant 11).
		s.logf("notification not sent: the email job was not queued. workspace=%s category=%s%s", e.WorkspaceID, e.Category, errorField(e.Category, err))
	}
}

func (s *Router) recordDigest(ctx context.Context, e Event, recipient store.NotificationRecipient, prefs store.NotificationPreferences, now time.Time) {
	cadence, hour := prefs.DigestCadence, prefs.DigestUTCHour
	if prefs.Version == 0 || (cadence != CadenceHourly && cadence != CadenceDaily) {
		cadence, hour = DefaultDigestSchedule()
	}
	deliverAfter, windowKey := NextDigestWindow(now, cadence, hour)
	id, err := newEntryID()
	if err != nil {
		s.logf("notification not recorded: no entry ID was available. workspace=%s category=%s", e.WorkspaceID, e.Category)
		return
	}
	inserted, err := s.Store.InsertNotificationDigestEntry(ctx, store.NotificationDigestEntry{
		ID: id, UserID: recipient.UserID, WorkspaceID: e.WorkspaceID, Category: e.Category,
		SourceEventKey: occurrenceKey(e.WorkspaceID, e.Key),
		SubjectType:    e.SubjectType, SubjectID: e.SubjectID,
		Title: cleanLine(e.Title, maxTitleRunes), Summary: cleanLine(e.Summary, maxSummaryRunes), TargetPath: e.TargetPath,
		CreatedAt: now, DeliverAfter: deliverAfter,
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.logf("notification not recorded: the digest entry write failed. workspace=%s category=%s%s", e.WorkspaceID, e.Category, errorField(e.Category, err))
		return
	}
	if !inserted {
		// A hook that ran again for the same occurrence (invariant 8).
		return
	}
	if ctx.Err() != nil {
		return
	}
	args := queue.NotificationDigestArgs{WorkspaceID: e.WorkspaceID, UserID: recipient.UserID, WindowKey: windowKey, DeliverAfter: deliverAfter}
	if _, err := s.Enqueue(ctx, e.WorkspaceID, args.Kind(), args.UniqueKey(), args, notificationDigestMaxAttempts, now, deliverAfter); err != nil {
		if ctx.Err() != nil {
			return
		}
		// The entry stays pending for the person's next digest job
		// (invariants 10 and 11).
		s.logf("notification digest not scheduled: the digest job was not queued, so the entry waits for the next digest. workspace=%s category=%s%s", e.WorkspaceID, e.Category, errorField(e.Category, err))
	}
}

// CheckRecipient is the email_send recipient check (component-email-delivery
// invariant 8; component-operator-notifications invariants 7 and 9). It
// reads fresh: the account must be active and hold view_workspace in every
// named workspace. A refusal is (false, nil); a read error is returned so the
// attempt fails as a transient error.
func (s *Router) CheckRecipient(ctx context.Context, userID string, workspaceIDs []string) (bool, error) {
	if s == nil || s.Identities == nil {
		return false, errors.New("notification recipient check: no identity reader")
	}
	if userID == "" {
		return false, nil
	}
	if len(workspaceIDs) == 0 {
		_, err := s.Identities.GetCallerIdentity(ctx, userID, "")
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	for _, workspaceID := range workspaceIDs {
		allowed, err := s.canView(ctx, userID, workspaceID)
		if err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

// canView reads whether an active account holds view_workspace in one
// workspace. A missing account or membership is (false, nil).
func (s *Router) canView(ctx context.Context, userID, workspaceID string) (bool, error) {
	if workspaceID == "" {
		return false, nil
	}
	identity, err := s.Identities.GetCallerIdentity(ctx, userID, workspaceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return core.RoleAllows(identity.Role, core.CapabilityViewWorkspace), nil
}

const (
	maxTitleRunes   = 200
	maxSummaryRunes = 600
)

// cleanLine folds every control character, line breaks included, to a space
// and bounds the text, so a title can never break an email header.
func cleanLine(text string, limit int) string {
	var b strings.Builder
	count := 0
	space := false
	for _, r := range strings.TrimSpace(text) {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
				space = true
				count++
			}
			continue
		}
		if count >= limit {
			break
		}
		b.WriteRune(r)
		space = false
		count++
	}
	return strings.TrimSpace(b.String())
}

// ActorUserID returns the person who made the change in ctx, or empty for a
// system actor, a runner, a link, or a provider (invariant 14).
func ActorUserID(ctx context.Context) string {
	actor := store.ActorFromContext(ctx)
	return PersonActor(actor.ID, actor.Role)
}

// RequirementProposalEvent is the proposals event of a newly committed
// pending requirement version, or false when the version is not pending or
// is an equivalent pending version an earlier write stored (deduplicated)
// (component-operator-notifications, Category mapping). The key holds the
// requirement and its pending version.
func RequirementProposalEvent(workspaceID, title string, version core.RequirementVersion, actorUserID string) (Event, bool) {
	// A deduplicated version is a pending version an earlier write stored:
	// this write committed no new one.
	if version.Confirmed || version.Retired || version.Deduplicated || version.RequirementID == "" || version.Version <= 0 {
		return Event{}, false
	}
	return Event{
		WorkspaceID: workspaceID, Key: "requirement:" + version.RequirementID + ":v" + strconv.Itoa(version.Version),
		ActorUserID: actorUserID, Category: CategoryProposals,
		SubjectType: SubjectRequirement, SubjectID: VersionedSubject(version.RequirementID, version.Version),
		Title:      requirementTitle(title, version.RequirementID),
		Summary:    "A new requirement version waits for confirmation.",
		TargetPath: InboxPath(workspaceID, "decisions", "requirement:"+version.RequirementID+":"+strconv.Itoa(version.Version)),
	}, true
}

// SystemDesignProposalEvent is the proposals event of a newly committed
// pending System Design version, or false when the version is not pending
// or is deduplicated.
func SystemDesignProposalEvent(workspaceID, title string, version core.SystemDesignVersion, actorUserID string) (Event, bool) {
	if version.Confirmed || version.Dismissed || version.Deduplicated || version.DocumentID == "" || version.Version <= 0 {
		return Event{}, false
	}
	return Event{
		WorkspaceID: workspaceID, Key: "system_design:" + version.DocumentID + ":v" + strconv.Itoa(version.Version),
		ActorUserID: actorUserID, Category: CategoryProposals,
		SubjectType: SubjectSystemDesign, SubjectID: VersionedSubject(version.DocumentID, version.Version),
		Title:      requirementTitle(title, version.DocumentID),
		Summary:    "A new System Design version waits for confirmation.",
		TargetPath: InboxPath(workspaceID, "decisions", "system_design:"+version.DocumentID+":"+strconv.Itoa(version.Version)),
	}, true
}

// DecisionProposalEvent is the proposals event of a newly committed pending
// decision, or false when the decision is not pending.
func DecisionProposalEvent(workspaceID string, decision core.Decision, actorUserID string) (Event, bool) {
	if decision.Status != core.DecisionProposed || decision.ID == "" {
		return Event{}, false
	}
	return Event{
		WorkspaceID: workspaceID, Key: "decision:" + decision.ID,
		ActorUserID: actorUserID, Category: CategoryProposals,
		SubjectType: SubjectDecision, SubjectID: decision.ID,
		Title:      "Decision " + decision.ID,
		Summary:    "A new decision waits for confirmation.",
		TargetPath: InboxPath(workspaceID, "decisions", "decision:"+decision.ID),
	}, true
}

// DriftEvent is the proposals event of a newly recorded drift record. The
// key holds the stored drift ID, so a repeated observation of the same drift
// notifies nobody again. It links to the workspace's Monitor page
// (invariant 12).
func DriftEvent(workspaceID, driftID, repository string) Event {
	title := "Drift in " + cleanLine(repository, maxTitleRunes)
	if strings.TrimSpace(repository) == "" {
		title = "Drift found"
	}
	return Event{
		WorkspaceID: workspaceID, Key: "drift:" + driftID,
		Category:    CategoryProposals,
		SubjectType: SubjectDrift, SubjectID: driftID,
		Title:      title,
		Summary:    "The monitor found a change that differs from the confirmed documents.",
		TargetPath: MonitorPath(workspaceID),
	}
}

// Feedback event copy (component-operator-notifications v6 invariant 20;
// component-feedback-reports invariants 5 and 35). The fixed copy names no
// report: it is what an email states when the report cannot be read.
const (
	feedbackFixedTitle        = "New feedback report"
	feedbackFixedSummary      = "A new feedback report is in the Inbox."
	replyMessageFixedTitle    = "New message"
	replyMessageFixedSummary  = "A new message from a reply link is in the Inbox."
	replyMessageSubjectPrefix = "New message from a reply link"
)

// The fields a failed feedback read names in its log line.
const (
	feedbackFailedReport      = "report"
	feedbackFailedEnvironment = "environment_name"
	feedbackFailedCrate       = "crate_name"
)

// FeedbackReportEvent is the feedback event of a newly created report or
// reply-link message, named with the report's stored, redacted text and
// never with text as it arrived. name is the environment's name for a
// watcher's report and the crate's name for a reply message. When the copy
// cannot be built, the event holds the fixed copy and failed names the field
// that was missing; otherwise failed is empty. The key, the subject, and
// the Inbox link are the same in both cases.
func FeedbackReportEvent(workspaceID string, report store.FeedbackReport, name string) (e Event, failed string) {
	title, summary, subject, failed := feedbackCopy(report, name)
	if failed != "" {
		return fixedFeedbackEvent(workspaceID, report.ID, report.IsReplyMessage()), failed
	}
	e = feedbackEvent(workspaceID, report.ID, title, summary)
	e.feedback = &subject
	return e, ""
}

// fixedFeedbackEvent is the feedback event of a report that cannot be read:
// fixed copy and the report ID, which is the report's Inbox key.
func fixedFeedbackEvent(workspaceID, reportID string, replyMessage bool) Event {
	title, summary := fixedFeedbackCopy(replyMessage)
	return feedbackEvent(workspaceID, reportID, title, summary)
}

func fixedFeedbackCopy(replyMessage bool) (title, summary string) {
	if replyMessage {
		return replyMessageFixedTitle, replyMessageFixedSummary
	}
	return feedbackFixedTitle, feedbackFixedSummary
}

func feedbackEvent(workspaceID, reportID, title, summary string) Event {
	return Event{
		WorkspaceID: workspaceID, Key: "feedback_report:" + reportID,
		Category:    CategoryFeedback,
		SubjectType: SubjectFeedbackReport, SubjectID: reportID,
		Title:      title,
		Summary:    summary,
		TargetPath: InboxPath(workspaceID, "", reportID),
	}
}

// feedbackKindWords are the kind words the dashboard prints
// (web/src/components/reports/report-text.ts, kindLabels).
var feedbackKindWords = map[string]string{
	store.FeedbackReportError:   "Error",
	store.FeedbackReportAlert:   "Alert",
	store.FeedbackReportMessage: "Message",
}

// replyMessageTypeWords are the words of a reply message's type.
var replyMessageTypeWords = map[string]string{
	store.ReplyMessageProblem: "Problem",
	store.ReplyMessageRequest: "Request",
}

// feedbackCopy builds a feedback email's title and the line under it from
// the stored report and the resolved name (invariant 20):
//
//   - A watcher's report: the title is the summary, and the line is
//     "<Kind> in <environment name>, service <service>. Seen <n> times.",
//     without ", service <service>" when the report states no service, and
//     with "Seen 1 time." for a count of 1.
//   - A reply message: the title is the summary, and the line is
//     "<Problem|Request> from a reply link for crate <crate name>."
//
// Every value is one clean line. The title is cut to maxTitleRunes and the
// line to maxSummaryRunes, each cut ending with "…". The fixed words and the
// whole count are kept first, and the names share the rest of the line, so a
// long name never hides the count. A blank summary, an unknown kind or type,
// or a blank name fails the copy, and failed names the field.
func feedbackCopy(report store.FeedbackReport, name string) (title, summary string, subject feedbackSubject, failed string) {
	title = cutRunes(cleanLine(report.Summary, math.MaxInt), maxTitleRunes)
	name = cleanLine(name, math.MaxInt)
	if report.IsReplyMessage() {
		word, known := replyMessageTypeWords[report.MessageType]
		switch {
		case title == "" || !known:
			return "", "", feedbackSubject{}, feedbackFailedReport
		case name == "":
			return "", "", feedbackSubject{}, feedbackFailedCrate
		}
		prefix := word + " from a reply link for crate "
		crate := cutRunes(name, max(maxSummaryRunes-utf8.RuneCountInString(prefix)-len("."), 1))
		return title, cutRunes(prefix+crate+".", maxSummaryRunes), feedbackSubject{reply: true}, ""
	}
	word, known := feedbackKindWords[report.Kind]
	switch {
	case title == "" || !known:
		return "", "", feedbackSubject{}, feedbackFailedReport
	case name == "":
		return "", "", feedbackSubject{}, feedbackFailedEnvironment
	}
	service := cleanLine(report.Service, math.MaxInt)
	seen := ". Seen " + strconv.FormatInt(report.Count, 10) + " times."
	if report.Count == 1 {
		seen = ". Seen 1 time."
	}
	const serviceWords = ", service "
	budget := maxSummaryRunes - utf8.RuneCountInString(word+" in "+seen)
	if service != "" {
		budget -= utf8.RuneCountInString(serviceWords)
	}
	environmentLimit, serviceLimit := budget, 0
	if service != "" {
		environmentLimit, serviceLimit = shareRunes(budget, utf8.RuneCountInString(name), utf8.RuneCountInString(service))
	}
	line := word + " in " + cutRunes(name, max(environmentLimit, 1))
	if service != "" {
		line += serviceWords + cutRunes(service, max(serviceLimit, 1))
	}
	line += seen
	return title, cutRunes(line, maxSummaryRunes), feedbackSubject{kind: strings.ToLower(word), environment: name}, ""
}

// shareRunes shares a budget of runes between two values of lengths a and
// b: each gets half, and the space a shorter value leaves goes to the
// longer one.
func shareRunes(budget, a, b int) (int, int) {
	half := budget / 2
	switch {
	case a+b <= budget:
		return a, b
	case a <= budget-half:
		return a, budget - a
	case b <= half:
		return budget - b, b
	}
	return budget - half, half
}

// feedbackRow is the copy of an open feedback report's digest row from the
// flush's read of the report and its details: the environment's name for a
// watcher's report, and the crate of the reply link for a reply message.
// A missing or blank name gives the fixed copy and names the failed field.
func feedbackRow(report store.FeedbackReport, details store.FeedbackReportDetails) *FeedbackRow {
	name := details.Environments[report.EnvironmentID].Name
	if report.IsReplyMessage() {
		name = details.Replies[report.ReplyLinkID()].CrateName
	}
	title, summary, _, failed := feedbackCopy(report, name)
	if failed != "" {
		title, summary = fixedFeedbackCopy(report.IsReplyMessage())
	}
	return &FeedbackRow{Title: title, Summary: summary, Failed: failed, EnvironmentID: report.EnvironmentID}
}

// FeedbackReportsReader reads stored reports with their details as one
// answer. store.ReportReadStore satisfies it.
type FeedbackReportsReader interface {
	ReadFeedbackReports(ctx context.Context, reportIDs []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error)
}

// CrateNameReader reads the names of a workspace's crates. store.CrateStore
// satisfies it.
type CrateNameReader interface {
	CrateNames(ctx context.Context, ids []string) (map[string]string, error)
}

// NotifyFeedbackReports notifies the feedback category of the reports one
// report request created, after the request's write committed. It reads the
// reports and their environments once, in one store call, whatever the
// number of reports and recipients, and builds each event from the stored
// report (component-operator-notifications v6 invariants 11, 14, and 20). A
// failed read, or a report or environment name the read does not return,
// gives that report the fixed copy and one log line that holds IDs only; it
// never stops the send. It returns nothing and never reaches the request.
// With mail disabled it reads nothing.
func (s *Router) NotifyFeedbackReports(ctx context.Context, reader FeedbackReportsReader, workspaceID, environmentID string, reportIDs []string) {
	if !s.enabled() || len(reportIDs) == 0 {
		return
	}
	defer s.recoverFeedback(workspaceID)
	ctx = feedbackReadContext(ctx, workspaceID)
	if ctx.Err() != nil {
		s.logFeedbackExpired(workspaceID, environmentID, "", reportIDs)
		return
	}
	var (
		reports map[string]store.FeedbackReport
		details store.FeedbackReportDetails
		read    bool
	)
	if reader != nil {
		list, answered, err := reader.ReadFeedbackReports(ctx, reportIDs)
		if ctx.Err() != nil {
			s.logFeedbackExpired(workspaceID, environmentID, "", reportIDs)
			return
		}
		if err == nil {
			read, details = true, answered
			reports = make(map[string]store.FeedbackReport, len(list))
			for _, report := range list {
				reports[report.ID] = report
			}
		}
	}
	events := make([]Event, 0, len(reportIDs))
	failures := map[string][]string{}
	for _, id := range reportIDs {
		report, found := reports[id]
		if !read || !found {
			failures[feedbackFailedReport] = append(failures[feedbackFailedReport], id)
			events = append(events, fixedFeedbackEvent(workspaceID, id, false))
			continue
		}
		event, failed := FeedbackReportEvent(workspaceID, report, details.Environments[report.EnvironmentID].Name)
		if failed != "" {
			failures[failed] = append(failures[failed], id)
		}
		events = append(events, event)
	}
	for _, field := range []string{feedbackFailedReport, feedbackFailedEnvironment, feedbackFailedCrate} {
		if ids := failures[field]; len(ids) > 0 {
			s.logFeedbackFailure(workspaceID, environmentID, ids, field)
		}
	}
	for i, event := range events {
		if ctx.Err() != nil {
			s.logFeedbackExpired(workspaceID, environmentID, "", reportIDs[i:])
			return
		}
		s.notifyFeedback(ctx, event)
		if ctx.Err() != nil {
			s.logFeedbackExpired(workspaceID, environmentID, "", reportIDs[i:])
			return
		}
	}
}

// NotifyReplyMessage notifies the feedback category of a stored reply
// message, after its write committed. report is the stored report the write
// returned, so the message text it names is the stored, redacted summary.
// It reads the crate's name once through crates, and never reads the report
// again. A nil reader, a failed read, or a missing or blank name gives the
// fixed copy and one log line that holds IDs only; it never stops the send
// (invariants 11, 14, and 20). With mail disabled it reads nothing.
func (s *Router) NotifyReplyMessage(ctx context.Context, crates CrateNameReader, workspaceID string, report store.FeedbackReport, crateID string) {
	if !s.enabled() || report.ID == "" {
		return
	}
	defer s.recoverFeedback(workspaceID)
	ctx = feedbackReadContext(ctx, workspaceID)
	if ctx.Err() != nil {
		s.logFeedbackExpired(workspaceID, "", crateID, []string{report.ID})
		return
	}
	if !report.IsReplyMessage() {
		s.logFeedbackFailure(workspaceID, report.EnvironmentID, []string{report.ID}, feedbackFailedReport)
		s.notifyFeedback(ctx, fixedFeedbackEvent(workspaceID, report.ID, true))
		if ctx.Err() != nil {
			s.logFeedbackExpired(workspaceID, report.EnvironmentID, crateID, []string{report.ID})
		}
		return
	}
	var name string
	if crates != nil && crateID != "" {
		names, err := crates.CrateNames(ctx, []string{crateID})
		if ctx.Err() != nil {
			s.logFeedbackExpired(workspaceID, "", crateID, []string{report.ID})
			return
		}
		if err == nil {
			name = names[crateID]
		}
	}
	event, failed := FeedbackReportEvent(workspaceID, report, name)
	if failed != "" {
		s.logFeedbackFailure(workspaceID, report.EnvironmentID, []string{report.ID}, failed)
	}
	s.notifyFeedback(ctx, event)
	if ctx.Err() != nil {
		s.logFeedbackExpired(workspaceID, "", crateID, []string{report.ID})
	}
}

// feedbackReadContext scopes a feedback hook's reads to the workspace and
// the notifications system actor while preserving ctx's deadline and
// cancellation. Independent feedback jobs supply their own bounded background
// context so HTTP request cancellation never reaches them.
func feedbackReadContext(ctx context.Context, workspaceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return store.WithWorkspace(store.WithActor(ctx, store.SystemActor("notifications")), workspaceID)
}

// recoverFeedback keeps a fault of a feedback hook from the caller's write
// path, as Notify does.
func (s *Router) recoverFeedback(workspaceID string) {
	if recovered := recover(); recovered != nil {
		s.logf("notification not routed: routing stopped on an internal fault. workspace=%s category=%s", workspaceID, CategoryFeedback)
	}
}

// logFeedbackFailure logs one line for a feedback email that uses the fixed
// copy. It holds IDs and a fixed field name only: never an error, a name,
// report text, a link value, or a rendered part (invariant 20). An unknown
// ID is empty.
func (s *Router) logFeedbackFailure(workspaceID, environmentID string, reportIDs []string, field string) {
	s.logf("Feedback email uses fixed text. workspace=%s environment_id=%s report_id=%s outcome=read_failed field=%s",
		workspaceID, environmentID, strings.Join(reportIDs, ","), field)
}

// logFeedbackExpired logs one plain-English line when feedback notification
// work stops on context expiry or cancellation. It holds IDs only: never an
// error, a name, report text, a link value, or a rendered part (invariant 20;
// DEC-126).
func (s *Router) logFeedbackExpired(workspaceID, environmentID, crateID string, reportIDs []string) {
	if crateID != "" {
		s.logf("Conveyor stopped reply message notifications because the time limit passed. workspace=%s crate_id=%s report_id=%s",
			workspaceID, crateID, strings.Join(reportIDs, ","))
		return
	}
	s.logf("Conveyor stopped feedback report notifications because the time limit passed. workspace=%s environment_id=%s report_id=%s",
		workspaceID, environmentID, strings.Join(reportIDs, ","))
}

// Forum post event keys (component-operator-notifications v5 invariants 8
// and 19). The key holds the event kind and the committed post ID, escaped
// so that no ID can end the kind part: a thread's ID for a new thread and
// the comment's ID for a comment. A hook that runs again for the same post
// builds the same key.
const (
	ForumThreadCreatedKind  = "forum.thread_created"
	ForumCommentCreatedKind = "forum.comment_created"
)

// ForumPostKey returns the occurrence key of a committed post.
func ForumPostKey(kind, postID string) string {
	return kind + ":" + url.QueryEscape(postID)
}

// maxForumAuthorRunes bounds the author's name in a Forum email, so a long
// display name cannot take the whole subject line.
const maxForumAuthorRunes = 80

// forumAuthorName is the post's author as the email names it: a person's
// recorded display name, or a Companion connection's name with its verified
// agent handle. Each part is one clean line, and a missing name reads as
// fixed copy. It never holds post text (invariant 19).
func forumAuthorName(author store.ForumAuthor) string {
	if author.ActorType == store.ForumActorCompanion {
		name := cutRunes(cleanLine(author.CompanionName, math.MaxInt), maxForumAuthorRunes)
		if name == "" {
			name = "A Companion connection"
		}
		if handle := cleanLine(author.AgentHandle, maxForumAuthorRunes); handle != "" {
			name += " (@" + handle + ")"
		}
		return name
	}
	name := cutRunes(cleanLine(author.DisplayName, math.MaxInt), maxForumAuthorRunes)
	if name == "" {
		return "A workspace member"
	}
	return name
}

// forumPostEvent is the forum event of a committed post, or false when the
// post is not a whole thread or comment record. Its title is the stored
// thread title and its summary names the author. It holds no body text and
// no station, and it links to the thread on the Forum page
// (component-operator-notifications v5 invariants 12, 15, and 19). A
// Companion post has no posting person, so ActorUserID is empty and the
// connection's owner is treated as any other member.
func forumPostEvent(post ForumPost) (Event, bool) {
	if post.WorkspaceID == "" || post.ThreadID == "" {
		return Event{}, false
	}
	author := forumAuthorName(post.Author)
	e := Event{
		WorkspaceID: post.WorkspaceID, ActorUserID: forumPostPerson(post), Category: CategoryForum,
		SubjectType: SubjectForumThread, SubjectID: post.ThreadID,
		Title: post.ThreadTitle, TargetPath: ForumThreadPath(post.WorkspaceID, post.ThreadID),
	}
	switch {
	case post.Kind == store.ForumPostThread && post.CommentID == "":
		e.Key = ForumPostKey(ForumThreadCreatedKind, post.ThreadID)
		e.Summary = author + " mentioned you in a new thread."
	case post.Kind == store.ForumPostComment && post.CommentID != "":
		e.Key = ForumPostKey(ForumCommentCreatedKind, post.CommentID)
		e.Summary = "New reply from " + author + "."
	default:
		return Event{}, false
	}
	return e, true
}

func requirementTitle(title, id string) string {
	if strings.TrimSpace(title) != "" {
		return title
	}
	return id
}
