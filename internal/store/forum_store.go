package store

import (
	"context"
	"errors"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Workspace Forum persistence (component-forum v2; req-forum v2 REQ-1 to
// REQ-4; DEC-170). This file holds the backend-neutral contract: the records,
// the store calls, and the typed refusals. forum_validation.go holds the
// bounds every backend checks before a write, and forum_events.go the nine
// audit events. The Forum is never authority: no Forum record or event is a
// lineage node, a task event, a proposal, an Inbox item, or work-order context
// input (req-forum AC-1.1, AC-1.2; component-forum invariants 1 and 8;
// DEC-170(1), (6)).

// ForumThreadState is the closed set of thread states (component-forum,
// State and failure).
type ForumThreadState string

const (
	ForumThreadOpen     ForumThreadState = "open"
	ForumThreadResolved ForumThreadState = "resolved"
	ForumThreadArchived ForumThreadState = "archived"
)

// Valid reports whether s is one of the three thread states.
func (s ForumThreadState) Valid() bool {
	return s == ForumThreadOpen || s == ForumThreadResolved || s == ForumThreadArchived
}

// Author actor types of a post (component-forum, Public surfaces).
const (
	ForumActorUser      = "user"
	ForumActorCompanion = "companion"
)

// Link target kinds and relations (component-forum invariant 12).
const (
	ForumLinkTask           = "task"
	ForumLinkRequirement    = "requirement"
	ForumLinkSystemDesign   = "system_design"
	ForumLinkDecision       = "decision"
	ForumLinkFeedbackReport = "feedback_report"
	ForumLinkRepoPath       = "repo_path"

	// ForumRelationRelated is a link a person adds, ForumRelationOrigin the
	// task link a claim-originated post adds, and ForumRelationGraduatedTask
	// the link a graduation records.
	ForumRelationRelated       = "related"
	ForumRelationOrigin        = "origin"
	ForumRelationGraduatedTask = "graduated_task"
)

// Post kinds of a ForumPostResult.
const (
	ForumPostThread  = "thread"
	ForumPostComment = "comment"
)

// Typed refusals of the Forum store. The Forum service maps each to its wire
// code (component-forum, State and failure): ErrForumValidation to 422
// validation_failed, ErrNotFound to 404 not_found, ErrForumForbidden to 403
// forbidden, ErrForumSubforumArchived to 409 subforum_archived,
// ErrForumThreadArchived to 409 thread_archived, ErrForumThreadHumansOnly to
// 409 thread_humans_only, ErrForumClaimPostLimit to 429
// claim_post_limit_reached, ErrForumSlugConflict to 409 slug_conflict, and
// ErrForumIdempotencyConflict to 409 idempotency_conflict. No refusal carries
// driver text or post text.
var (
	ErrForumValidation          = errors.New("forum request is invalid")
	ErrForumForbidden           = errors.New("forum request is forbidden")
	ErrForumSubforumArchived    = errors.New("forum sub-forum is archived")
	ErrForumThreadArchived      = errors.New("forum thread is archived")
	ErrForumThreadHumansOnly    = errors.New("forum thread accepts posts from people only")
	ErrForumClaimPostLimit      = errors.New("forum claim post limit reached")
	ErrForumSlugConflict        = errors.New("forum sub-forum slug is already used in this workspace")
	ErrForumIdempotencyConflict = errors.New("forum graduation key names another task")
)

// ForumSubforum is one sub-forum. ArchivedAt is nil for an active sub-forum.
type ForumSubforum struct {
	ID             string     `json:"id"`
	WorkspaceID    string     `json:"workspace_id"`
	Slug           string     `json:"slug"`
	Name           string     `json:"name"`
	Description    string     `json:"description"`
	HumansOnly     bool       `json:"humans_only"`
	MaxAgentRounds int        `json:"max_agent_rounds"`
	ArchivedAt     *time.Time `json:"archived_at"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// Archived reports whether the sub-forum is archived.
func (s ForumSubforum) Archived() bool { return s.ArchivedAt != nil }

// ForumSubforumInput creates a sub-forum. A nil HumansOnly is false and a nil
// MaxAgentRounds is 3 (component-forum, Public surfaces).
type ForumSubforumInput struct {
	Slug           string
	Name           string
	Description    string
	HumansOnly     *bool
	MaxAgentRounds *int
}

// ForumSubforumPatch changes a sub-forum. A nil field keeps its value; an
// explicit false or zero is a change. The slug never changes.
type ForumSubforumPatch struct {
	Name           *string
	Description    *string
	HumansOnly     *bool
	MaxAgentRounds *int
}

// ForumSubforumQuery lists sub-forums in creation order, then ID. Page nil
// reads every row (no default page, component-forum Public surfaces).
type ForumSubforumQuery struct {
	IncludeArchived bool
	Page            *PageQuery
}

// ForumSubforumPage is one page of sub-forums with the total the query
// selects.
type ForumSubforumPage struct {
	Subforums []ForumSubforum `json:"subforums"`
	Total     int             `json:"total"`
}

// ForumAuthor is the recorded author of a post. ActorID and ActorRole are the
// typed actor that wrote it. A person carries UserID and DisplayName; a
// Companion connection carries CompanionID, CompanionName, OwnerUserID, and
// an optional AgentHandle. DisplayName and CompanionName are read when the
// record is built, so a renamed or revoked connection shows its current name
// (component-forum, Public surfaces; component-companions v4 §5).
type ForumAuthor struct {
	ActorType     string         `json:"actor_type"`
	ActorID       string         `json:"actor_id"`
	ActorRole     core.ActorRole `json:"actor_role"`
	UserID        string         `json:"user_id,omitempty"`
	DisplayName   string         `json:"display_name,omitempty"`
	CompanionID   string         `json:"companion_id,omitempty"`
	CompanionName string         `json:"companion_name,omitempty"`
	OwnerUserID   string         `json:"owner_user_id,omitempty"`
	AgentHandle   string         `json:"agent_handle,omitempty"`
}

// ForumMention is one resolved person mention: the stored user ID and the
// display name read when the record is built.
type ForumMention struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
}

// ForumThread is one thread. HasUnread is set only for a person's read and is
// nil for a Companion (component-forum invariant 14).
type ForumThread struct {
	ID                string           `json:"id"`
	WorkspaceID       string           `json:"workspace_id"`
	SubforumID        string           `json:"subforum_id"`
	Title             string           `json:"title"`
	Body              string           `json:"body,omitempty"`
	State             ForumThreadState `json:"state"`
	HumansOnly        bool             `json:"humans_only"`
	Author            ForumAuthor      `json:"author"`
	MentionedUsers    []ForumMention   `json:"mentioned_users"`
	MentionedHandles  []string         `json:"mentioned_handles"`
	OriginWorkOrderID string           `json:"origin_work_order_id,omitempty"`
	LastActivityAt    time.Time        `json:"last_activity_at"`
	CommentCount      int              `json:"comment_count"`
	CreatedAt         time.Time        `json:"created_at"`
	UpdatedAt         time.Time        `json:"updated_at"`
	HasUnread         *bool            `json:"has_unread,omitempty"`
}

// ForumComment is one comment. ParentCommentID is empty for a top-level
// comment.
type ForumComment struct {
	ID                string         `json:"id"`
	WorkspaceID       string         `json:"workspace_id"`
	ThreadID          string         `json:"thread_id"`
	ParentCommentID   string         `json:"parent_comment_id,omitempty"`
	Body              string         `json:"body"`
	Author            ForumAuthor    `json:"author"`
	MentionedUsers    []ForumMention `json:"mentioned_users"`
	MentionedHandles  []string       `json:"mentioned_handles"`
	OriginWorkOrderID string         `json:"origin_work_order_id,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
}

// ForumThreadLink is one lightweight link of a thread. IdempotencyKey is set
// only on a graduated_task link (component-forum invariants 12 and 13).
type ForumThreadLink struct {
	ID             string    `json:"id"`
	WorkspaceID    string    `json:"workspace_id"`
	ThreadID       string    `json:"thread_id"`
	TargetKind     string    `json:"target_kind"`
	TargetRef      string    `json:"target_ref"`
	Relation       string    `json:"relation"`
	CreatedBy      string    `json:"created_by"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// ForumThreadDetail is a thread with its links in creation order, then ID.
type ForumThreadDetail struct {
	Thread ForumThread       `json:"thread"`
	Links  []ForumThreadLink `json:"links"`
}

// ForumLinkInput names one link target. The relation is set by the server.
type ForumLinkInput struct {
	TargetKind string `json:"target_kind"`
	TargetRef  string `json:"target_ref"`
}

// ForumClaim names a live work-order claim a post is made under. Only the
// work order ID is stored with the post; the session ID never is
// (component-forum invariant 5).
type ForumClaim struct {
	WorkOrderID string
	SessionID   string
}

// ForumThreadInput creates a thread. The author is the context actor. Title
// and Body are the text after secret redaction (component-forum invariant 6);
// MentionedUserIDs and MentionedHandles are the mentions the service resolved
// (component-forum invariant 10). A nil HumansOnly copies the sub-forum's flag.
type ForumThreadInput struct {
	SubforumID       string
	Title            string
	Body             string
	HumansOnly       *bool
	Links            []ForumLinkInput
	MentionedUserIDs []string
	MentionedHandles []string
	Claim            *ForumClaim
}

// ForumCommentInput creates a comment on ThreadID. An empty ParentCommentID
// makes a top-level comment.
type ForumCommentInput struct {
	ThreadID         string
	ParentCommentID  string
	Body             string
	MentionedUserIDs []string
	MentionedHandles []string
	Claim            *ForumClaim
}

// ForumPostState is the locked state a post is judged on: the sub-forum and,
// for a comment, the thread, both read under their row locks, and whether the
// post is claim-originated. The service's ForumPostCheck reads it to apply
// humans_only (component-forum invariant 11).
type ForumPostState struct {
	Kind            string
	Actor           core.Actor
	Subforum        ForumSubforum
	Thread          *ForumThread
	ClaimOriginated bool
	ClaimTaskID     string
}

// ForumPostCheck is the service's pure judgment of a locked post. It must
// not call the store. A non-nil result refuses the post before the claim post
// count and before any write.
type ForumPostCheck func(ForumPostState) error

// ForumPostResult is a committed post with the metadata the service needs
// after commit: the post kind, the thread as it stands after the post, the
// comment when the post is a comment, the links the post stored, the
// sub-forum's max_agent_rounds at commit, and the resolved mention user IDs.
type ForumPostResult struct {
	Kind             string            `json:"kind"`
	WorkspaceID      string            `json:"workspace_id"`
	Thread           ForumThread       `json:"thread"`
	Comment          *ForumComment     `json:"comment,omitempty"`
	Links            []ForumThreadLink `json:"links"`
	MaxAgentRounds   int               `json:"max_agent_rounds"`
	MentionedUserIDs []string          `json:"mentioned_user_ids"`
}

// ForumThreadPatch changes a thread's state, humans_only, or both. Every
// transition and flag change is allowed in every state (component-forum
// invariant 11).
type ForumThreadPatch struct {
	State      *ForumThreadState
	HumansOnly *bool
}

// ForumThreadQuery lists threads by last_activity_at descending, then ID.
// SubforumID, State, and Q filter; UnreadOnly keeps threads unread by the
// context person. Q is a literal, case-sensitive substring of the title or
// body. Page nil reads every row.
type ForumThreadQuery struct {
	SubforumID string
	State      ForumThreadState
	UnreadOnly bool
	Q          string
	Page       *PageQuery
}

// ForumThreadPage is one page of threads with the total the filters select.
type ForumThreadPage struct {
	Threads []ForumThread `json:"threads"`
	Total   int           `json:"total"`
}

// ForumCommentPage is one page of a thread's comments by created_at
// ascending, then ID, with the thread's total comment count.
type ForumCommentPage struct {
	Comments []ForumComment `json:"comments"`
	Total    int            `json:"total"`
}

// ForumGraduationInput records the graduated_task link of a task that
// normal intake created for a thread under IdempotencyKey.
type ForumGraduationInput struct {
	IdempotencyKey string
	TaskID         string
}

// ForumGraduationResult is the thread after a graduation with its links, the
// graduated_task link, and whether this call stored it.
type ForumGraduationResult struct {
	Detail  ForumThreadDetail `json:"detail"`
	Link    ForumThreadLink   `json:"link"`
	Created bool              `json:"created"`
}

// ForumReadCursor is the context person's private read mark on a thread.
type ForumReadCursor struct {
	ThreadID   string    `json:"thread_id"`
	LastReadAt time.Time `json:"last_read_at"`
}

// ForumMember is one active member of the workspace for mention resolution.
type ForumMember struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
}

// ForumMemberPage is one page of members by display name, then user ID.
type ForumMemberPage struct {
	Members []ForumMember `json:"members"`
	Total   int           `json:"total"`
}

// ForumStore persists the Workspace Forum (component-forum v2 Public
// surfaces; component-persistence). Every call reads the workspace from the
// context and fails closed without it; every read, join, and write is scoped
// by it, so an ID from another workspace is ErrNotFound and writes nothing.
// Every write requires a complete context actor and commits with its audit
// event, except AdvanceForumReadCursor, which writes no event.
type ForumStore interface {
	// ListForumSubforums lists active sub-forums, archived ones too when
	// asked, in creation order, then ID.
	ListForumSubforums(ctx context.Context, query ForumSubforumQuery) (ForumSubforumPage, error)
	// GetForumSubforum reads one sub-forum, archived ones included.
	GetForumSubforum(ctx context.Context, subforumID string) (ForumSubforum, error)
	// CreateForumSubforum stores a sub-forum and appends
	// forum.subforum_created. A slug any sub-forum of the workspace holds,
	// archived ones included, is ErrForumSlugConflict.
	CreateForumSubforum(ctx context.Context, input ForumSubforumInput) (ForumSubforum, error)
	// UpdateForumSubforum applies a patch and appends forum.subforum_updated
	// when a value changes. A patch that names no field is
	// ErrForumValidation.
	UpdateForumSubforum(ctx context.Context, subforumID string, patch ForumSubforumPatch) (ForumSubforum, error)
	// ArchiveForumSubforum archives a sub-forum and appends
	// forum.subforum_archived. Archiving an archived sub-forum succeeds and
	// writes nothing.
	ArchiveForumSubforum(ctx context.Context, subforumID string) (ForumSubforum, error)

	// ListForumThreads lists threads without bodies. A person's rows carry
	// has_unread; a Companion's do not, and a Companion's UnreadOnly is
	// ErrForumValidation.
	ListForumThreads(ctx context.Context, query ForumThreadQuery) (ForumThreadPage, error)
	// GetForumThread reads a thread with its body and links.
	GetForumThread(ctx context.Context, threadID string) (ForumThreadDetail, error)
	// CreateForumThread stores an open thread with its initial links, a
	// claim's origin link, the author's read mark when the author is a
	// person, and forum.thread_created in one commit.
	CreateForumThread(ctx context.Context, input ForumThreadInput, check ForumPostCheck) (ForumPostResult, error)
	// UpdateForumThread applies a state or humans_only patch and appends
	// forum.thread_updated when a value changes.
	UpdateForumThread(ctx context.Context, threadID string, patch ForumThreadPatch) (ForumThread, error)

	// ListForumComments reads one flat page of a thread's comments, each
	// with its parent ID.
	ListForumComments(ctx context.Context, threadID string, page *PageQuery) (ForumCommentPage, error)
	// CreateForumComment stores a comment, ensures a claim's origin link,
	// advances the thread's activity and comment count, moves the author's
	// read mark when the author is a person, and appends
	// forum.comment_created in one commit.
	CreateForumComment(ctx context.Context, input ForumCommentInput, check ForumPostCheck) (ForumPostResult, error)
	// CountForumClaimPosts counts the threads and comments stored under a
	// work order in the workspace, in every state. It is informational; the
	// creates enforce the bound under their own locks.
	CountForumClaimPosts(ctx context.Context, workOrderID string) (int, error)

	// ListForumThreadLinks reads a thread's links in creation order, then ID.
	ListForumThreadLinks(ctx context.Context, threadID string) ([]ForumThreadLink, error)
	// GetForumThreadLink reads one link of a thread.
	GetForumThreadLink(ctx context.Context, threadID, linkID string) (ForumThreadLink, error)
	// AddForumThreadLink stores a related link after it checks the target
	// and appends forum.link_added. A link the thread already holds is
	// returned with created false and no event.
	AddForumThreadLink(ctx context.Context, threadID string, input ForumLinkInput) (ForumThreadLink, bool, error)
	// RemoveForumThreadLink removes one link of any relation and appends
	// forum.link_removed. A missing link is ErrNotFound.
	RemoveForumThreadLink(ctx context.Context, threadID, linkID string) error

	// GetForumGraduatedLink reads the graduated_task link a thread holds
	// under an exact idempotency key, or ErrNotFound.
	GetForumGraduatedLink(ctx context.Context, threadID, idempotencyKey string) (ForumThreadLink, error)
	// RecordForumGraduation stores the graduated_task link of a task that
	// intake created and appends forum.thread_graduated, after it rechecks
	// the key, the thread state, the link capacity, and the task under the
	// thread lock. A key already stored for the same task returns that link
	// with created false; for another task it is
	// ErrForumIdempotencyConflict.
	RecordForumGraduation(ctx context.Context, threadID string, input ForumGraduationInput) (ForumGraduationResult, error)

	// AdvanceForumReadCursor moves the context person's read mark to the
	// thread's last activity, never backward, and writes no event.
	AdvanceForumReadCursor(ctx context.Context, threadID string) (ForumReadCursor, error)
	// ListForumMembers lists the workspace members whose account is active
	// by display name, then user ID.
	ListForumMembers(ctx context.Context, page *PageQuery) (ForumMemberPage, error)
}
