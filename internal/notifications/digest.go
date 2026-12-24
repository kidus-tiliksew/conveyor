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
func (s *Router) FlushDigest(ctx context.Context, workspaceID string, args queue.NotificationDigestArgs) error {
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
	qualifying, stalls, states, err := s.qualifying(ctx, args.UserID, entries, now)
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
	selected = foldStalls(selected, stalls)
	if len(selected) == 0 {
		return nil
	}
	view := s.digestView(ctx, selected, states, now)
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
		// A digest with a feedback row logs no error text, which could
		// echo report text (invariant 20).
		category := ""
		if slices.ContainsFunc(selected, func(entry store.NotificationDigestEntry) bool { return entry.Category == CategoryFeedback }) {
			category = CategoryFeedback
		}
		s.logf("notification digest not sent: the email job was not queued after the entries were marked, so they are lost. workspace=%s%s", workspaceID, errorField(category, err))
	}
	return nil
}

// errDigestRead is the fixed retry error: the job stream stores it, so it
// carries no value from a read.
var errDigestRead = errors.New("notification digest: a read before the send failed")

// qualifying returns the IDs of entries the person can still view whose
// action still stands (invariant 9). An open feedback report's entry takes
// the row copy that the subject check read with the report's state: the
// stored summary and the line with the count the report holds now
// (invariant 20). It is set on the entry in entries by index, so the rows
// FlushDigest renders show it, and no other read is made for the row. A copy
// that fell back to the fixed text logs one line that holds IDs only.
//
// A task entry stands only while the task's live occurrence is the one the
// entry stores, so an entry of a wait that closed never reads as open
// because a later wait of the same reason opened, whether or not that later
// wait has an entry of its own (approved plan: "preserve the specific gate/order/head/proposal occurrence so
// digest pruning never treats a later, unrelated wait as the original").
//
// A stalled entry stands while the task is stalled now on the entry's work
// order. Its live stall is read once per task, before the entries are
// marked, and returned with the entry, so the digest line can describe the
// current stall (stallLine; operator decision of 2026-12-08 05:40:56Z).
// Each task state it reads is returned by workspace and task ID, so the
// digest rows reuse it and read each task once (rowStations).
func (s *Router) qualifying(ctx context.Context, userID string, entries []store.NotificationDigestEntry, now time.Time) (map[string]bool, map[string]stallLine, map[string]TaskState, error) {
	visible := map[string]bool{}
	out := map[string]bool{}
	stalls := map[string]stallLine{}
	states := map[string]TaskState{}
	live := map[string]*stallLine{}
	for i, entry := range entries {
		allowed, seen := visible[entry.WorkspaceID]
		if !seen {
			// The person's role stays stored during an archive, so the
			// workspace state decides first and no subject is read.
			open, err := s.open(ctx, entry.WorkspaceID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !open {
				visible[entry.WorkspaceID] = false
				continue
			}
			allowed, err = s.canView(store.WithWorkspace(ctx, entry.WorkspaceID), userID, entry.WorkspaceID)
			if err != nil {
				return nil, nil, nil, err
			}
			visible[entry.WorkspaceID] = allowed
		}
		if !allowed {
			continue
		}
		if order := stalledEntryOrder(entry); order != "" && s.Tasks != nil {
			key := entry.WorkspaceID + "\x00" + entry.SubjectID
			line, read := live[key]
			if !read {
				state, err := s.Tasks(store.WithWorkspace(ctx, entry.WorkspaceID), entry.SubjectID, now)
				switch {
				case errors.Is(err, store.ErrNotFound):
				case err != nil:
					return nil, nil, nil, err
				default:
					states[key] = state
					if reason, _, ok := taskReason(state); ok && reason == ReasonStalled && state.OrderID != "" {
						line = &stallLine{orderID: state.OrderID, title: state.Title, summary: stallSummary(state.StallReason)}
					}
				}
				live[key] = line
			}
			if line == nil || line.orderID != order {
				// No longer stalled, or stalled on another order: dropped.
				continue
			}
			out[entry.ID] = true
			stalls[entry.ID] = *line
			continue
		}
		if actionRequired(entry.Category) && s.Subjects != nil {
			status, err := s.Subjects(store.WithWorkspace(ctx, entry.WorkspaceID), entry)
			if err != nil {
				return nil, nil, nil, err
			}
			if !status.Open {
				continue
			}
			if row := status.Feedback; row != nil && entry.SubjectType == SubjectFeedbackReport {
				if row.Failed != "" {
					s.logFeedbackFailure(entry.WorkspaceID, row.EnvironmentID, []string{entry.SubjectID}, row.Failed)
				}
				entries[i].Title, entries[i].Summary = row.Title, row.Summary
			}
		}
		out[entry.ID] = true
	}
	return out, stalls, states, nil
}

// stallLine is a task's current stall as a digest line shows it: the order it
// is stalled on, the task's title now, and the summary of the stall reason
// now.
type stallLine struct {
	orderID, title, summary string
}

// stalledEntryOrder returns the work order a stalled task entry names, or
// empty for any other entry.
func stalledEntryOrder(entry store.NotificationDigestEntry) string {
	reason, occurrence, ok := taskOccurrenceOf(entry)
	if !ok || reason != ReasonStalled {
		return ""
	}
	return stalledOrderOf(occurrence)
}

// foldStalls keeps one line per stalled task: of the selected entries for a
// task stalled now, the newest one, with the title and summary of the
// current stall in place of the stored ones. The other entries of that task
// were marked delivered with every loaded entry and are not shown (operator
// decision of 2026-12-08 05:40:56Z: "At send time the digest shows a
// stalled task once, if it is stalled now on that work order, described by
// its current stall. Older entries for the same order fold into that one
// line ... Nothing new is stored").
func foldStalls(selected []store.NotificationDigestEntry, stalls map[string]stallLine) []store.NotificationDigestEntry {
	keep := map[string]int{}
	for i, entry := range selected {
		if _, stalled := stalls[entry.ID]; !stalled {
			continue
		}
		key := entry.WorkspaceID + "\x00" + entry.SubjectID
		if j, seen := keep[key]; !seen || newerEntry(entry, selected[j]) {
			keep[key] = i
		}
	}
	out := make([]store.NotificationDigestEntry, 0, len(selected))
	for i, entry := range selected {
		line, stalled := stalls[entry.ID]
		if !stalled {
			out = append(out, entry)
			continue
		}
		if keep[entry.WorkspaceID+"\x00"+entry.SubjectID] != i {
			continue
		}
		// The current title gets the same cleaning a stored title got when
		// the entry was recorded; an empty result keeps the stored title
		// (CodeRabbit thread on digest.go:260).
		if title := cleanLine(line.title, maxTitleRunes); title != "" {
			entry.Title = title
		}
		entry.Summary = line.summary
		out = append(out, entry)
	}
	return out
}

func newerEntry(a, b store.NotificationDigestEntry) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// TaskEventKey is the occurrence key of a task reason: the task, the reason,
// and the committed identifier of the write that opened it
// (invariant 13).
func TaskEventKey(taskID, reason, opened string) string {
	return SubjectTask + ":" + taskID + ":" + reason + ":" + opened
}

// taskOccurrenceOf reads the reason and the occurrence identity back from a
// task entry's source key, "<workspace>:task:<task>:<reason>:<occurrence>".
func taskOccurrenceOf(entry store.NotificationDigestEntry) (reason, occurrence string, ok bool) {
	if entry.SubjectType != SubjectTask {
		return "", "", false
	}
	rest, ok := strings.CutPrefix(entry.SourceEventKey, entry.WorkspaceID+":"+SubjectTask+":"+entry.SubjectID+":")
	if !ok {
		return "", "", false
	}
	reason, occurrence, ok = strings.Cut(rest, ":")
	return reason, occurrence, ok && reason != "" && occurrence != ""
}

// SubjectReader is what StoreSubjects reads. store.Store satisfies it.
type SubjectReader interface {
	GetRequirementVersion(ctx context.Context, requirementID string, version int) (core.RequirementVersion, error)
	GetSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesignVersion, error)
	GetDecision(ctx context.Context, id string) (core.Decision, error)
	ReadFeedbackReport(ctx context.Context, reportID string) (store.FeedbackReport, store.FeedbackReportDetails, error)
}

// TaskOccurrence reads a task's notified reason and the identity of its live
// occurrence (StoreTaskOccurrence).
type TaskOccurrence func(ctx context.Context, taskID string) (reason, occurrence string, err error)

// DriftOpen reports whether a drift record is still unresolved.
type DriftOpen func(ctx context.Context, driftID string) (bool, error)

// StoreSubjects returns the digest subject check over the store
// (invariant 9; AC-2.3). A task entry stays while the task's notified reason
// is the entry's reason and its live occurrence is the entry's occurrence. A
// proposal entry stays while its version is pending, a drift entry
// while the drift record is unresolved, and a feedback entry while the
// report is open. A subject that no longer exists does not qualify. Every
// other read error is returned.
//
// A feedback entry reads its report once, with its details
// (ReadFeedbackReport). The same read decides whether the report is open and
// gives an open report's row copy: its stored summary, its kind, the
// environment's name or the reply link's crate name, and the count it holds
// now (component-operator-notifications v6 invariant 20). The row makes no
// other read.
func StoreSubjects(reader SubjectReader, task TaskOccurrence, drift DriftOpen) SubjectCheck {
	return func(ctx context.Context, entry store.NotificationDigestEntry) (SubjectStatus, error) {
		status, err := subjectOpen(ctx, reader, task, drift, entry)
		if errors.Is(err, store.ErrNotFound) {
			return SubjectStatus{}, nil
		}
		if err != nil {
			return SubjectStatus{}, err
		}
		return status, nil
	}
}

func subjectOpen(ctx context.Context, reader SubjectReader, task TaskOccurrence, drift DriftOpen, entry store.NotificationDigestEntry) (SubjectStatus, error) {
	if entry.SubjectType == SubjectFeedbackReport {
		report, details, err := reader.ReadFeedbackReport(ctx, entry.SubjectID)
		if err != nil {
			return SubjectStatus{}, err
		}
		if report.State != store.FeedbackReportOpen {
			return SubjectStatus{}, nil
		}
		return SubjectStatus{Open: true, Feedback: feedbackRow(report, details)}, nil
	}
	open, err := subjectStands(ctx, reader, task, drift, entry)
	return SubjectStatus{Open: open}, err
}

func subjectStands(ctx context.Context, reader SubjectReader, task TaskOccurrence, drift DriftOpen, entry store.NotificationDigestEntry) (bool, error) {
	switch entry.SubjectType {
	case SubjectTask:
		wantReason, wantOccurrence, ok := taskOccurrenceOf(entry)
		if !ok {
			// A key with no occurrence names no wait that can be checked.
			return false, nil
		}
		reason, occurrence, err := task(ctx, entry.SubjectID)
		if err != nil {
			return false, err
		}
		if wantReason == ReasonStalled {
			// A stored stall stands while the task is stalled now on the
			// stored work order (stalledStands). The flush itself reads the
			// live stall and folds a task's stall entries into one line;
			// this check serves a router with no task reader.
			return reason == ReasonStalled && stalledStands(wantOccurrence, occurrence), nil
		}
		return reason == wantReason && occurrence == wantOccurrence, nil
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
// and ID. Each task row shows the task's station as the task reads at now
// (rowStations); states holds the task states this flush already read.
func (s *Router) digestView(ctx context.Context, entries []store.NotificationDigestEntry, states map[string]TaskState, now time.Time) digestModel {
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
	stations := s.rowStations(ctx, sorted, states, now)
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
			workspace.Groups = append(workspace.Groups, digestGroup{Category: entry.Category, Label: categoryLabel(entry.Category), Tone: toneFor(entry.Category)})
		}
		group := &workspace.Groups[len(workspace.Groups)-1]
		item := digestItem{Title: entry.Title, Summary: entry.Summary, URL: link(s.PublicURL, entry.TargetPath)}
		if entry.SubjectType == SubjectTask {
			item.Belt = newBelt(entry.Category, stations[entry.WorkspaceID+"\x00"+entry.SubjectID])
		}
		group.Items = append(group.Items, item)
	}
	if len(model.Workspaces) > 0 {
		model.SettingsURL = model.Workspaces[0].SettingsURL
	}
	return model
}

// rowStations reads the station of each task the entries name, once per
// task, at now: the column the task is in when the digest is sent
// (component-operator-notifications invariant 15). Only rows whose subject is
// a task are read. A failed read gives that task's rows no station and logs
// one line that holds no title; it never fails the digest (invariant 11).
// A task state that this flush already read at now, for the stall check, is
// reused. The map keys are the workspace and the task ID.
func (s *Router) rowStations(ctx context.Context, entries []store.NotificationDigestEntry, states map[string]TaskState, now time.Time) map[string]string {
	stations := map[string]string{}
	if s.Tasks == nil {
		return stations
	}
	read := map[string]bool{}
	for _, entry := range entries {
		key := entry.WorkspaceID + "\x00" + entry.SubjectID
		if entry.SubjectType != SubjectTask || read[key] {
			continue
		}
		read[key] = true
		scoped := store.WithWorkspace(ctx, entry.WorkspaceID)
		state, known := states[key]
		var err error
		if !known {
			state, err = s.Tasks(scoped, entry.SubjectID, now)
		}
		var name string
		if err == nil {
			if resolve := state.station(); resolve != nil {
				name, err = resolve(scoped)
			}
		}
		if err != nil {
			s.logf("notification digest station not shown: the task station read failed, so the row has no belt. workspace=%s error=%q", entry.WorkspaceID, logText(err))
			continue
		}
		stations[key] = name
	}
	return stations
}
