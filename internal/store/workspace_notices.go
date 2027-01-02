package store

// workspaceNoticeEventKinds are the task-less workspace events whose commit
// changes what a statement read serves without a task event: a requirement
// version, System Design version, or decision proposed, confirmed, or
// dismissed, a decision's links replaced, a workspace role granted, changed, or revoked, including an
// invitation redeemed at sign-up, a crate created, renamed, closed, or
// reopened, a workspace archived or restored, each reply link created or revoked, each feedback report
// change, and each Forum audit event. Each raises one `workspace` notice for its
// workspace when it commits, so a response memo that holds the pending
// proposals or the caller's capabilities is dropped at once (DEC-140(3);
// component-persistence invariant 23; component-next-action invariant 58).
// Every backend's shared workspace event writer consults this one list.
var workspaceNoticeEventKinds = map[string]bool{
	"requirement.version_proposed":          true,
	"requirement.version_confirmed":         true,
	"requirement.version_dismissed":         true,
	"requirement.version_retired":           true,
	"requirement.archived":                  true,
	"requirement.restored":                  true,
	"system_design.version_proposed":        true,
	"system_design.version_confirmed":       true,
	"system_design.version_dismissed":       true,
	"system_design.archived":                true,
	"system_design.restored":                true,
	"decision.proposed":                     true,
	"decision.confirmed":                    true,
	"decision.dismissed":                    true,
	DecisionAdoptedEvent:                    true,
	DecisionScopeUpdatedEvent:               true,
	DecisionActivatedEvent:                  true,
	DecisionLapsedEvent:                     true,
	"decision.archived":                     true,
	"decision.supersession_sweep_dismissed": true,
	"workspace.membership_granted":          true,
	"workspace.membership_revoked":          true,
	// A connected or replaced App starts the webhook delivery status again, so
	// a running GitHub fallback must read that status. An installation or a new
	// webhook secret keeps the connection and raises nothing.
	"workspace.github_app_connected": true,
	"workspace.github_app_replaced":  true,
	// An archive or a restore changes what every member and agent can read, so
	// an open page and a waiting stream learn of it at once.
	WorkspaceArchivedEvent: true,
	WorkspaceRestoredEvent: true,
	// A crate's name and state reach task rows and inbox items.
	CrateCreatedEvent:  true,
	CrateUpdatedEvent:  true,
	CrateClosedEvent:   true,
	CrateReopenedEvent: true,
	// A report change raises its workspace notice, so an open page learns of
	// it. A later entry that only updates a report appends no event and
	// raises none (component-feedback-reports invariant 20).
	FeedbackReportOpenedEvent:        true,
	FeedbackReportReopenedEvent:      true,
	FeedbackReportLinkedEvent:        true,
	FeedbackReportLinkConfirmedEvent: true,
	FeedbackReportLinkRemovedEvent:   true,
	FeedbackReportClosedEvent:        true,
	FeedbackReportFixTaskSetEvent:    true,
	// A return to the Inbox raises its own notice
	// (component-feedback-reports invariants 20 and 32).
	FeedbackReportCameBackEvent: true,
	// A failed automatic fix changes the served count, and a pause returns the
	// report to the Inbox. A queued fix changes nothing that a page shows.
	FeedbackReportAutoFixFailedEvent: true,
	FeedbackReportAutoFixPausedEvent: true,
	// A reply link created or revoked, also by the close of its crate,
	// reaches the crate read (component-reply-links invariant 16).
	CrateReplyLinkCreatedEvent: true,
	CrateReplyLinkRevokedEvent: true,
	// A workspace's or a crate's decision mode reaches every open page that
	// shows the mode of one of its tasks.
	DecisionModeChangedEvent: true,
	// Each Forum audit event raises one notice, so an open Forum page learns
	// of the change; a read mark writes no event and raises none
	// (component-forum invariants 14 and 15).
	ForumSubforumCreatedEvent:  true,
	ForumSubforumUpdatedEvent:  true,
	ForumSubforumArchivedEvent: true,
	ForumThreadCreatedEvent:    true,
	ForumThreadUpdatedEvent:    true,
	ForumCommentCreatedEvent:   true,
	ForumLinkAddedEvent:        true,
	ForumLinkRemovedEvent:      true,
	ForumThreadGraduatedEvent:  true,
}

// WorkspaceEventRaisesNotice reports whether a committed task-less event of
// kind raises a `workspace` notice. A task event raises its `task` notice
// instead, so the caller passes only events without a task ID.
func WorkspaceEventRaisesNotice(kind string) bool {
	return workspaceNoticeEventKinds[kind]
}
