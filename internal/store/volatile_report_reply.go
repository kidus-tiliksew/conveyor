package store

import (
	"context"
	"fmt"
)

// RecordReplyMessage implements ReplyMessageStore. The text is redacted
// before the mutex is taken. The memory write mutex serializes every report
// write, reply-link write, and act, so the link check, the count of the
// crate's messages in the Inbox, and the write see one state, and every
// check runs before the first write (component-feedback-reports invariant
// 35; component-reply-links invariants 5 and 11).
func (m *volatileMemory) RecordReplyMessage(ctx context.Context, message ReplyMessage) (FeedbackReport, error) {
	if _, err := RequireActor(ctx); err != nil {
		return FeedbackReport{}, err
	}
	prepared, err := PrepareReplyMessage(ctx, m, message)
	if err != nil {
		return FeedbackReport{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.Lock()
	defer m.mu.Unlock()
	link, ok := m.replyLinks[memoryScopedKey{workspace: workspace, id: prepared.LinkID}]
	if !ok {
		return FeedbackReport{}, fmt.Errorf("%w: reply link %s", ErrNotFound, prepared.LinkID)
	}
	if !link.Active() {
		return FeedbackReport{}, ErrReplyLinkRevoked
	}
	if m.replyMessagesInInboxLocked(workspace, link.CrateID) >= MaxReplyMessagesInInbox {
		return FeedbackReport{}, ErrReplyMessageLimit
	}
	held := map[string]bool{}
	for scope, reports := range m.feedbackReportState.reports {
		if scope.workspace != workspace {
			continue
		}
		for _, report := range reports {
			held[report.ID] = true
		}
	}
	write, err := PlanReplyMessage(ctx, prepared, cloneReplyLinkRecord(link), func(id string) (bool, error) { return held[id], nil })
	if err != nil {
		return FeedbackReport{}, err
	}
	scope := memoryScopedKey{workspace: workspace}
	if m.feedbackReportState.reports[scope] == nil {
		m.feedbackReportState.reports[scope] = map[string]FeedbackReport{}
	}
	m.feedbackReportState.reports[scope][write.Report.Key] = cloneFeedbackReport(write.Report)
	m.feedbackReportState.byID[memoryScopedKey{workspace: workspace, id: write.Report.ID}] = feedbackReportLocation{scope: scope, key: write.Report.Key}
	m.putFeedbackReportLinkLocked(workspace, feedbackReportLinkRowOf(write.Link))
	m.appendEventLocked(ctx, write.Event)
	return cloneFeedbackReport(write.Report), nil
}

// replyMessagesInInboxLocked counts the open reply messages of the
// workspace in the Inbox whose reply link belongs to the crate, the links
// the crate revoked or replaced included. The count follows the link each
// message came through, not the report's current links, so a person's
// removal of a message's crate link keeps it in the count
// (component-reply-links invariant 11).
func (m *volatileMemory) replyMessagesInInboxLocked(workspace, crateID string) int {
	count := 0
	for _, report := range m.feedbackReportState.reports[memoryScopedKey{workspace: workspace}] {
		if !report.IsReplyMessage() || report.State != FeedbackReportOpen || !report.InInbox {
			continue
		}
		if link, ok := m.replyLinks[memoryScopedKey{workspace: workspace, id: report.ReplyLinkID()}]; ok && link.CrateID == crateID {
			count++
		}
	}
	return count
}
