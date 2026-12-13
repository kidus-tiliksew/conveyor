package store

import (
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The nine task-less Forum workspace audit events (component-forum v2,
// Public surfaces, invariant 15). Each commits in the transaction of its
// change and raises one workspace notice on commit. A link stored with a
// post or a graduation rides on that write's event; forum.link_added is only
// for a link added on its own.
const (
	ForumSubforumCreatedEvent  = "forum.subforum_created"
	ForumSubforumUpdatedEvent  = "forum.subforum_updated"
	ForumSubforumArchivedEvent = "forum.subforum_archived"
	ForumThreadCreatedEvent    = "forum.thread_created"
	ForumThreadUpdatedEvent    = "forum.thread_updated"
	ForumCommentCreatedEvent   = "forum.comment_created"
	ForumLinkAddedEvent        = "forum.link_added"
	ForumLinkRemovedEvent      = "forum.link_removed"
	ForumThreadGraduatedEvent  = "forum.thread_graduated"
)

// ForumAuditEventKinds lists every Forum audit kind.
var ForumAuditEventKinds = []string{
	ForumSubforumCreatedEvent, ForumSubforumUpdatedEvent, ForumSubforumArchivedEvent,
	ForumThreadCreatedEvent, ForumThreadUpdatedEvent, ForumCommentCreatedEvent,
	ForumLinkAddedEvent, ForumLinkRemovedEvent, ForumThreadGraduatedEvent,
}

// ForumEventAudit is the payload of a Forum audit event: scoped identifiers
// and typed actor metadata only. It never holds a title, a body, a
// description, a credential, or a session ID (component-forum invariant 15).
type ForumEventAudit struct {
	WorkspaceID       string   `json:"workspace_id"`
	SubforumID        string   `json:"subforum_id,omitempty"`
	ThreadID          string   `json:"thread_id,omitempty"`
	CommentID         string   `json:"comment_id,omitempty"`
	ParentCommentID   string   `json:"parent_comment_id,omitempty"`
	LinkIDs           []string `json:"link_ids,omitempty"`
	TaskID            string   `json:"task_id,omitempty"`
	OriginWorkOrderID string   `json:"origin_work_order_id,omitempty"`
	ChangedFields     []string `json:"changed_fields,omitempty"`
	ActorType         string   `json:"actor_type,omitempty"`
	CompanionID       string   `json:"companion_id,omitempty"`
	OwnerUserID       string   `json:"owner_user_id,omitempty"`
	AgentHandle       string   `json:"agent_handle,omitempty"`
}

// ForumAuditEvent builds one task-less Forum audit event of kind for actor.
// The event names the actor that the writer records; the backend writer still
// requires the complete context actor.
func ForumAuditEvent(kind, workspaceID string, actor core.Actor, at time.Time, audit ForumEventAudit) core.Event {
	audit.WorkspaceID = workspaceID
	audit.LinkIDs = slices.Clone(audit.LinkIDs)
	audit.ChangedFields = slices.Clone(audit.ChangedFields)
	if author, err := ForumAuthorOf(actor); err == nil {
		audit.ActorType = author.ActorType
		audit.CompanionID = author.CompanionID
		audit.OwnerUserID = author.OwnerUserID
		audit.AgentHandle = author.AgentHandle
	}
	return core.Event{Kind: kind, ActorID: actor.ID, ActorRole: actor.Role, At: ForumTime(at), Payload: core.JSONPayload(audit)}
}
