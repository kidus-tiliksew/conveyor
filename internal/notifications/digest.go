package notifications

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// notificationDigestMaxAttempts bounds the flush job's attempts. A failed
// read before the marking call retries; the marking call makes a later
// attempt send nothing twice (component-operator-notifications invariant 9).
const notificationDigestMaxAttempts = 5

// NextDigestWindow returns the next digest deadline strictly after now and
// its window key: the next UTC hour boundary for hourly, or the next
// occurrence of the UTC hour for daily (req-operator-notifications AC-2.2;
// component-operator-notifications, Public surfaces). The key holds the
// cadence and the UTC deadline.
func NextDigestWindow(now time.Time, cadence string, utcHour int) (time.Time, string) {
	now = now.UTC()
	var deadline time.Time
	if cadence == CadenceHourly {
		deadline = now.Truncate(time.Hour).Add(time.Hour)
	} else {
		cadence = CadenceDaily
		if utcHour < 0 || utcHour > MaxUTCHour {
			_, utcHour = DefaultDigestSchedule()
		}
		deadline = time.Date(now.Year(), now.Month(), now.Day(), utcHour, 0, 0, 0, time.UTC)
		if !deadline.After(now) {
			deadline = deadline.AddDate(0, 0, 1)
		}
	}
	return deadline, cadence + "@" + deadline.Format("2006-01-02T15Z")
}

// newEntryID returns a random digest entry ID within the stored bound.
func newEntryID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "nde_" + hex.EncodeToString(raw[:]), nil
}

// FlushDigest handles one notification_digest job (component-operator-
// notifications invariants 7, 9, 10, and 11; req-operator-notifications
// AC-2.2, AC-2.3, AC-3.3). workspaceID is the runtime envelope's workspace.
//
// It loads every due undelivered entry of the person across workspaces,
// decides which ones qualify, marks every loaded entry delivered in one store
// call, and renders only the qualifying entries that call returned. A read
// error before the marking call is returned so the queue retries. After the
// marking call nothing is retried: a render or enqueue failure loses those
// entries, within the advisory limit of DEC-159(4).
func (s *Service) FlushDigest(ctx context.Context, workspaceID string, args queue.NotificationDigestArgs) error {
	if !s.enabled() {
		return nil
	}
	if workspaceID == "" || args.WorkspaceID != workspaceID || args.UserID == "" || args.WindowKey == "" {
		s.logf("notification digest not sent: the job data is not valid, so the job completes. workspace=%s", workspaceID)
		return nil
	}
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("notifications")), workspaceID)
	now := s.now()
	if !args.DeliverAfter.IsZero() && now.Before(args.DeliverAfter) {
		return queue.Snooze(args.DeliverAfter.Sub(now))
	}
	person, err := s.Identities.GetCallerIdentity(ctx, args.UserID, "")
	if errors.Is(err, store.ErrNotFound) {
		// A deactivated account gets no digest (AC-3.3).
		return nil
	}
	if err != nil {
		return errDigestRead
	}
	entries, err := s.Store.ListDueNotificationDigestEntries(ctx, args.UserID, now)
	if err != nil {
		return errDigestRead
	}
	if len(entries) == 0 {
		return nil
	}
	qualifying, err := s.qualifying(ctx, args.UserID, entries)
	if err != nil {
		return errDigestRead
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	marked, err := s.Store.MarkNotificationDigestEntriesDelivered(ctx, args.UserID, ids, now)
	if err != nil {
		return errDigestRead
	}
	markedSet := make(map[string]bool, len(marked))
	for _, id := range marked {
		markedSet[id] = true
	}
	var selected []store.NotificationDigestEntry
	for _, entry := range entries {
		if markedSet[entry.ID] && qualifying[entry.ID] {
			selected = append(selected, entry)
		}
	}
	if len(selected) == 0 {
		return nil
	}
	view := s.digestView(ctx, selected)
	message, err := renderDigest(view)
	if err != nil {
		s.logf("notification digest not sent: the email did not render. workspace=%s", workspaceID)
		return nil
	}
	email := queue.EmailSendArgs{
		WorkspaceID:           workspaceID,
		IdempotencyKey:        "digest:" + args.UserID + ":" + args.WindowKey,
		To:                    person.Email,
		Subject:               message.Subject,
		Text:                  message.Text,
		HTML:                  message.HTML,
		RecipientUserID:       args.UserID,
		RecipientWorkspaceIDs: view.workspaceIDs(),
	}
	if _, err := s.Enqueue(ctx, workspaceID, email.Kind(), email.UniqueKey(), email, queue.EmailSendMaxAttempts, now, time.Time{}); err != nil {
		s.logf("notification digest not sent: the email job was not queued after the entries were marked, so they are lost. workspace=%s error=%q", workspaceID, logText(err))
	}
	return nil
}

// errDigestRead is the fixed retry error: the job stream stores it, so it
// carries no value from a read.
var errDigestRead = errors.New("notification digest: a read before the send failed")

// qualifying returns the IDs of entries the person can still view whose
// action still stands (invariant 9). Of several entries for the same task
// and reason, only the newest qualifies, so a later wait of the same kind
// never makes an older one read as open.
func (s *Service) qualifying(ctx context.Context, userID string, entries []store.NotificationDigestEntry) (map[string]bool, error) {
	visible := map[string]bool{}
	newest := map[string]store.NotificationDigestEntry{}
	for _, entry := range entries {
		if reason, ok := taskReasonOf(entry); ok {
			key := entry.WorkspaceID + "\x00" + entry.SubjectID + "\x00" + reason
			if current, seen := newest[key]; !seen || entry.CreatedAt.After(current.CreatedAt) || (entry.CreatedAt.Equal(current.CreatedAt) && entry.ID > current.ID) {
				newest[key] = entry
			}
		}
	}
	out := map[string]bool{}
	for _, entry := range entries {
		allowed, seen := visible[entry.WorkspaceID]
		if !seen {
			var err error
			allowed, err = s.canView(store.WithWorkspace(ctx, entry.WorkspaceID), userID, entry.WorkspaceID)
			if err != nil {
				return nil, err
			}
			visible[entry.WorkspaceID] = allowed
		}
		if !allowed {
			continue
		}
		if reason, ok := taskReasonOf(entry); ok {
			key := entry.WorkspaceID + "\x00" + entry.SubjectID + "\x00" + reason
			if newest[key].ID != entry.ID {
				continue
			}
		}
		if actionRequired(entry.Category) && s.Subjects != nil {
			open, err := s.Subjects(store.WithWorkspace(ctx, entry.WorkspaceID), entry)
			if err != nil {
				return nil, err
			}
			if !open {
				continue
			}
		}
		out[entry.ID] = true
	}
	return out, nil
}

// TaskEventKey is the occurrence key of a task reason: the task, the reason,
// and the committed identifier of the write that opened it
// (invariant 13).
func TaskEventKey(taskID, reason, opened string) string {
	return SubjectTask + ":" + taskID + ":" + reason + ":" + opened
}

// taskReasonOf reads the reason back from a task entry's source key.
func taskReasonOf(entry store.NotificationDigestEntry) (string, bool) {
	if entry.SubjectType != SubjectTask {
		return "", false
	}
	rest, ok := strings.CutPrefix(entry.SourceEventKey, entry.WorkspaceID+":"+SubjectTask+":"+entry.SubjectID+":")
	if !ok {
		return "", false
	}
	reason, _, ok := strings.Cut(rest, ":")
	return reason, ok && reason != ""
}

// SubjectReader is what StoreSubjects reads. store.Store satisfies it.
type SubjectReader interface {
	GetTask(ctx context.Context, id string) (core.Task, error)
	GetRequirementVersion(ctx context.Context, requirementID string, version int) (core.RequirementVersion, error)
	GetSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesignVersion, error)
	GetDecision(ctx context.Context, id string) (core.Decision, error)
	GetFeedbackReport(ctx context.Context, reportID string) (store.FeedbackReport, error)
}

// TaskReason reads a task's primary next-action reason. The daemon wires it
// to the store's next-action read.
type TaskReason func(ctx context.Context, taskID string) (string, error)

// DriftOpen reports whether a drift record is still unresolved.
type DriftOpen func(ctx context.Context, driftID string) (bool, error)

// StoreSubjects returns the digest subject check over the store
// (invariant 9; AC-2.3). A task entry stays while the task's primary reason
// is still the entry's reason; a parked entry stays while the task is
// parked. A proposal entry stays while its version is pending, a drift entry
// while the drift record is unresolved, and a feedback entry while the
// report is open. A subject that no longer exists does not qualify. Every
// other read error is returned.
func StoreSubjects(reader SubjectReader, reason TaskReason, drift DriftOpen) SubjectCheck {
	return func(ctx context.Context, entry store.NotificationDigestEntry) (bool, error) {
		open, err := subjectOpen(ctx, reader, reason, drift, entry)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return open, err
	}
}

func subjectOpen(ctx context.Context, reader SubjectReader, reason TaskReason, drift DriftOpen, entry store.NotificationDigestEntry) (bool, error) {
	switch entry.SubjectType {
	case SubjectTask:
		want, ok := taskReasonOf(entry)
		if !ok {
			return true, nil
		}
		if want == ReasonParked {
			task, err := reader.GetTask(ctx, entry.SubjectID)
			if err != nil {
				return false, err
			}
			return task.State == core.TaskParked, nil
		}
		current, err := reason(ctx, entry.SubjectID)
		if err != nil {
			return false, err
		}
		return current == want, nil
	case SubjectRequirement:
		id, version, ok := splitVersioned(entry.SubjectID)
		if !ok {
			return false, nil
		}
		item, err := reader.GetRequirementVersion(ctx, id, version)
		if err != nil {
			return false, err
		}
		return !item.Confirmed && !item.Retired, nil
	case SubjectSystemDesign:
		id, version, ok := splitVersioned(entry.SubjectID)
		if !ok {
			return false, nil
		}
		item, err := reader.GetSystemDesignVersion(ctx, id, version)
		if err != nil {
			return false, err
		}
		return !item.Confirmed && !item.Dismissed, nil
	case SubjectDecision:
		item, err := reader.GetDecision(ctx, entry.SubjectID)
		if err != nil {
			return false, err
		}
		return item.Status == core.DecisionProposed, nil
	case SubjectDrift:
		return drift(ctx, entry.SubjectID)
	case SubjectFeedbackReport:
		report, err := reader.GetFeedbackReport(ctx, entry.SubjectID)
		if err != nil {
			return false, err
		}
		return report.State == store.FeedbackReportOpen, nil
	}
	return false, nil
}

// VersionedSubject is the subject ID of a document proposal: the document ID
// and its pending version.
func VersionedSubject(documentID string, version int) string {
	return documentID + "@v" + itoa(version)
}

func splitVersioned(subject string) (string, int, bool) {
	at := strings.LastIndex(subject, "@v")
	if at <= 0 {
		return "", 0, false
	}
	version := 0
	for _, r := range subject[at+2:] {
		if r < '0' || r > '9' {
			return "", 0, false
		}
		version = version*10 + int(r-'0')
		if version > 1_000_000 {
			return "", 0, false
		}
	}
	return subject[:at], version, version > 0
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// digestView groups the selected entries by workspace and category in a
// fixed order: workspace name, category display order, then deliver time
// and ID.
func (s *Service) digestView(ctx context.Context, entries []store.NotificationDigestEntry) digestModel {
	names := map[string]string{}
	for _, entry := range entries {
		if _, ok := names[entry.WorkspaceID]; ok {
			continue
		}
		names[entry.WorkspaceID] = entry.WorkspaceID
		if workspace, err := s.Identities.GetWorkspace(ctx, entry.WorkspaceID); err == nil && workspace.Name != "" {
			names[entry.WorkspaceID] = workspace.Name
		}
	}
	sorted := slices.Clone(entries)
	order := map[string]int{}
	for i, category := range Categories {
		order[category] = i
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if names[a.WorkspaceID] != names[b.WorkspaceID] {
			return names[a.WorkspaceID] < names[b.WorkspaceID]
		}
		if a.WorkspaceID != b.WorkspaceID {
			return a.WorkspaceID < b.WorkspaceID
		}
		if order[a.Category] != order[b.Category] {
			return order[a.Category] < order[b.Category]
		}
		if !a.DeliverAfter.Equal(b.DeliverAfter) {
			return a.DeliverAfter.Before(b.DeliverAfter)
		}
		return a.ID < b.ID
	})
	model := digestModel{Count: len(sorted)}
	for _, entry := range sorted {
		if len(model.Workspaces) == 0 || model.Workspaces[len(model.Workspaces)-1].ID != entry.WorkspaceID {
			model.Workspaces = append(model.Workspaces, digestWorkspace{
				ID: entry.WorkspaceID, Name: names[entry.WorkspaceID],
				SettingsURL: link(s.PublicURL, settingsPath(entry.WorkspaceID)),
			})
		}
		workspace := &model.Workspaces[len(model.Workspaces)-1]
		if len(workspace.Groups) == 0 || workspace.Groups[len(workspace.Groups)-1].Category != entry.Category {
			workspace.Groups = append(workspace.Groups, digestGroup{Category: entry.Category, Label: categoryLabel(entry.Category)})
		}
		group := &workspace.Groups[len(workspace.Groups)-1]
		group.Items = append(group.Items, digestItem{
			Title: entry.Title, Summary: entry.Summary, URL: link(s.PublicURL, entry.TargetPath),
		})
	}
	if len(model.Workspaces) > 0 {
		model.SettingsURL = model.Workspaces[0].SettingsURL
	}
	return model
}
