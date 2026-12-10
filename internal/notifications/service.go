package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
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
}

// Subject types that digest pruning reads (invariant 9).
const (
	SubjectTask           = "task"
	SubjectRequirement    = "requirement"
	SubjectSystemDesign   = "system_design"
	SubjectDecision       = "decision"
	SubjectDrift          = "drift"
	SubjectFeedbackReport = "feedback_report"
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
// (invariant 9).
type SubjectCheck func(ctx context.Context, entry store.NotificationDigestEntry) (open bool, err error)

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
//   - Now is the injected UTC clock; nil reads time.Now.
//
// A nil *Router, or one with mail disabled, routes nothing.
type Router struct {
	Store       store.NotificationStore
	Identities  IdentityReader
	MailEnabled bool
	PublicURL   string
	Enqueue     EnqueueFunc
	Subjects    SubjectCheck
	Tasks       TaskStateReader
	Now         func() time.Time
	Logf        func(format string, args ...any)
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
	defer func() {
		// A routing fault must never reach the caller's write path.
		if recovered := recover(); recovered != nil {
			s.logf("notification not routed: routing stopped on an internal fault. workspace=%s category=%s", e.WorkspaceID, e.Category)
		}
	}()
	if e.WorkspaceID == "" || e.Key == "" || !knownCategory(e.Category) {
		s.logf("notification not routed: the event has no workspace, key, or known category. workspace=%s category=%s", e.WorkspaceID, e.Category)
		return
	}
	// The event is committed: routing keeps the caller's values but not its
	// cancellation, so a caller that ends early does not drop the routing.
	ctx = store.WithWorkspace(store.WithActor(context.WithoutCancel(ctx), store.SystemActor("notifications")), e.WorkspaceID)
	recipients, err := s.Store.ListNotificationRecipients(ctx, e.WorkspaceID)
	if err != nil {
		s.logf("notification not routed: the recipient read failed. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
		return
	}
	var subscriptions map[string]string
	if taskScoped(e.Category) && len(recipients) > 0 {
		if subscriptions, err = s.taskSubscriptions(ctx, e); err != nil {
			s.logf("notification not routed: the task subscription read failed. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
			return
		}
	}
	workspaceName := e.WorkspaceID
	now := s.now()
	nameRead, stationRead := false, false
	var eventBelt *belt
	for _, recipient := range recipients {
		mode, prefs, ok := s.route(ctx, e, recipient, subscriptions)
		if !ok || mode == ModeOff {
			continue
		}
		if !nameRead {
			nameRead = true
			if workspace, err := s.Identities.GetWorkspace(ctx, e.WorkspaceID); err == nil && workspace.Name != "" {
				workspaceName = workspace.Name
			}
		}
		switch mode {
		case ModeImmediate:
			// The station is read once, for the first immediate email, and
			// every later recipient reuses it. A digest entry reads its
			// station when the digest is sent.
			if !stationRead {
				stationRead = true
				eventBelt = s.eventBelt(ctx, e)
			}
			s.enqueueImmediate(ctx, e, workspaceName, eventBelt, recipient, now)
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

func (s *Router) enqueueImmediate(ctx context.Context, e Event, workspaceName string, eventBelt *belt, recipient store.NotificationRecipient, now time.Time) {
	model := immediateView(e, workspaceName, s.PublicURL)
	model.Belt = eventBelt
	message, err := renderImmediate(model)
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
		// Nothing repairs a missed enqueue (invariant 11).
		s.logf("notification not sent: the email job was not queued. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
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
		s.logf("notification not recorded: the digest entry write failed. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
		return
	}
	if !inserted {
		// A hook that ran again for the same occurrence (invariant 8).
		return
	}
	args := queue.NotificationDigestArgs{WorkspaceID: e.WorkspaceID, UserID: recipient.UserID, WindowKey: windowKey, DeliverAfter: deliverAfter}
	if _, err := s.Enqueue(ctx, e.WorkspaceID, args.Kind(), args.UniqueKey(), args, notificationDigestMaxAttempts, now, deliverAfter); err != nil {
		// The entry stays pending for the person's next digest job
		// (invariants 10 and 11).
		s.logf("notification digest not scheduled: the digest job was not queued, so the entry waits for the next digest. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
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

// FeedbackReportEvent is the feedback event of a newly created report or
// reply-link message. It carries no report text: only fixed copy and the
// report ID, which is the report's Inbox key.
func FeedbackReportEvent(workspaceID, reportID string, replyMessage bool) Event {
	title, summary := "New feedback report", "A new feedback report is in the Inbox."
	if replyMessage {
		title, summary = "New message", "A new message from a reply link is in the Inbox."
	}
	return Event{
		WorkspaceID: workspaceID, Key: "feedback_report:" + reportID,
		Category:    CategoryFeedback,
		SubjectType: SubjectFeedbackReport, SubjectID: reportID,
		Title:      title,
		Summary:    summary,
		TargetPath: InboxPath(workspaceID, "", reportID),
	}
}

func requirementTitle(title, id string) string {
	if strings.TrimSpace(title) != "" {
		return title
	}
	return id
}
