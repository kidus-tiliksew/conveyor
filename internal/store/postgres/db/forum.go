package db

// Hand-maintained SQL of the Workspace Forum tables (migration 194;
// component-forum; component-persistence). sqlc does not generate this file.
// PostgreSQL integration tests are its validation boundary. Every statement
// names the workspace, so no read, join, or write crosses workspaces. IDs
// compare and sort under the "C" collation, the byte order Go and
// SingleStore's binary collation use.

// ForumSubforumColumns is the column list every sub-forum read scans.
const ForumSubforumColumns = `workspace_id, id, slug, name, description, humans_only, max_agent_rounds, archived_at, created_at, updated_at`

// ForumSubforumSlugKey is the unique constraint of a workspace's slugs.
const ForumSubforumSlugKey = "forum_subforums_workspace_slug_key"

const (
	GetForumSubforum          = `SELECT ` + ForumSubforumColumns + ` FROM forum_subforums WHERE workspace_id=$1 AND id=$2`
	GetForumSubforumForUpdate = GetForumSubforum + ` FOR UPDATE`
	GetForumSubforumForShare  = GetForumSubforum + ` FOR SHARE`
	ForumSlugTaken            = `SELECT EXISTS (SELECT 1 FROM forum_subforums WHERE workspace_id=$1 AND slug=$2)`
	InsertForumSubforum       = `INSERT INTO forum_subforums (` + ForumSubforumColumns + `) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`
	UpdateForumSubforum       = `UPDATE forum_subforums SET name=$3, description=$4, humans_only=$5, max_agent_rounds=$6, archived_at=$7, updated_at=$8 WHERE workspace_id=$1 AND id=$2`
	CountForumSubforums       = `SELECT count(*) FROM forum_subforums WHERE workspace_id=$1 AND ($2::boolean OR archived_at IS NULL)`
	ListForumSubforums        = `SELECT ` + ForumSubforumColumns + ` FROM forum_subforums WHERE workspace_id=$1 AND ($2::boolean OR archived_at IS NULL)
ORDER BY created_at, id COLLATE "C" LIMIT $3 OFFSET $4`
)

// ForumThreadColumns is the column list every thread read scans, prefixed
// with the t alias.
const ForumThreadColumns = `t.workspace_id, t.id, t.subforum_id, t.title, t.body, t.state, t.humans_only, t.author_id, t.author_role,
t.companion_id, t.owner_user_id, t.agent_handle, t.mentioned_user_ids, t.mentioned_handles, t.origin_work_order_id,
t.last_activity_at, t.comment_count, t.created_at, t.updated_at`

const (
	GetForumThread          = `SELECT ` + ForumThreadColumns + ` FROM forum_threads t WHERE t.workspace_id=$1 AND t.id=$2`
	GetForumThreadForUpdate = GetForumThread + ` FOR UPDATE`
	GetForumThreadForShare  = GetForumThread + ` FOR SHARE`
	ForumThreadSubforum     = `SELECT subforum_id FROM forum_threads WHERE workspace_id=$1 AND id=$2`
	InsertForumThread       = `INSERT INTO forum_threads (workspace_id, id, subforum_id, title, body, state, humans_only, author_id, author_role,
companion_id, owner_user_id, agent_handle, mentioned_user_ids, mentioned_handles, origin_work_order_id, last_activity_at, comment_count,
created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`
	UpdateForumThreadState = `UPDATE forum_threads SET state=$3, humans_only=$4, updated_at=$5 WHERE workspace_id=$1 AND id=$2`
	// AdvanceForumThreadActivity counts a new comment in place and moves the
	// activity forward.
	AdvanceForumThreadActivity = `UPDATE forum_threads SET comment_count=comment_count+1, last_activity_at=$3, updated_at=$3 WHERE workspace_id=$1 AND id=$2`
	// ForumThreadReadMark reads the person's mark on one thread.
	ForumThreadReadMark = `SELECT last_read_at FROM forum_read_cursors WHERE workspace_id=$1 AND thread_id=$2 AND user_id=$3`
)

// ForumCommentColumns is the column list every comment read scans.
const ForumCommentColumns = `workspace_id, id, thread_id, parent_comment_id, body, author_id, author_role, companion_id, owner_user_id,
agent_handle, mentioned_user_ids, mentioned_handles, origin_work_order_id, created_at`

const (
	InsertForumComment = `INSERT INTO forum_comments (` + ForumCommentColumns + `) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`
	// ForumCommentParent reads a comment's thread and parent for the
	// same-thread depth walk.
	ForumCommentParent = `SELECT thread_id, parent_comment_id FROM forum_comments WHERE workspace_id=$1 AND id=$2`
	CountForumComments = `SELECT count(*) FROM forum_comments WHERE workspace_id=$1 AND thread_id=$2`
	ListForumComments  = `SELECT ` + ForumCommentColumns + ` FROM forum_comments WHERE workspace_id=$1 AND thread_id=$2
ORDER BY created_at, id COLLATE "C" LIMIT $3 OFFSET $4`
	// CountForumClaimPosts counts the threads and comments stored under a
	// work order in every state.
	CountForumClaimPosts = `SELECT (SELECT count(*) FROM forum_threads WHERE workspace_id=$1 AND origin_work_order_id=$2)
+ (SELECT count(*) FROM forum_comments WHERE workspace_id=$1 AND origin_work_order_id=$2)`
)

// ForumLinkColumns is the column list every link read scans.
const ForumLinkColumns = `workspace_id, id, thread_id, target_kind, target_ref, relation, created_by, idempotency_key, created_at`

const (
	InsertForumLink    = `INSERT INTO forum_thread_links (` + ForumLinkColumns + `) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`
	ListForumLinks     = `SELECT ` + ForumLinkColumns + ` FROM forum_thread_links WHERE workspace_id=$1 AND thread_id=$2 ORDER BY created_at, id COLLATE "C"`
	GetForumLink       = `SELECT ` + ForumLinkColumns + ` FROM forum_thread_links WHERE workspace_id=$1 AND thread_id=$2 AND id=$3`
	DeleteForumLink    = `DELETE FROM forum_thread_links WHERE workspace_id=$1 AND thread_id=$2 AND id=$3`
	GetForumGraduation = `SELECT ` + ForumLinkColumns + ` FROM forum_thread_links WHERE workspace_id=$1 AND thread_id=$2
AND relation='graduated_task' AND idempotency_key=$3`
)

// UpsertForumReadCursor stores the later of the prior mark and $4.
const UpsertForumReadCursor = `INSERT INTO forum_read_cursors (workspace_id, thread_id, user_id, last_read_at) VALUES ($1, $2, $3, $4)
ON CONFLICT (workspace_id, thread_id, user_id) DO UPDATE SET last_read_at=GREATEST(forum_read_cursors.last_read_at, EXCLUDED.last_read_at)
RETURNING last_read_at`

// Link target existence in the workspace (component-forum invariant 12).
const (
	ForumTaskExists           = `SELECT EXISTS (SELECT 1 FROM tasks WHERE workspace_id=$1 AND id=$2)`
	ForumRequirementExists    = `SELECT EXISTS (SELECT 1 FROM requirements WHERE workspace_id=$1 AND id=$2)`
	ForumSystemDesignExists   = `SELECT EXISTS (SELECT 1 FROM system_designs WHERE workspace_id=$1 AND id=$2)`
	ForumDecisionExists       = `SELECT EXISTS (SELECT 1 FROM decisions WHERE workspace_id=$1 AND id=$2)`
	ForumFeedbackReportExists = `SELECT EXISTS (SELECT 1 FROM feedback_reports WHERE workspace_id=$1 AND id=$2)`
	ForumRepositoryExists     = `SELECT EXISTS (SELECT 1 FROM repos WHERE workspace_id=$1 AND name=$2)`
)

// Claim and roster reads of a post (component-forum invariants 4 and 5).
const (
	// LockForumClaimWorkOrder locks the scoped work order a claim names, so
	// the claim post count and insert of every post under it serialize on
	// this row.
	LockForumClaimWorkOrder = `SELECT id, task_id, state, coalesce(session_id, ''), coalesce(claimant_id, ''), coalesce(companion_id, ''),
lease_expires_at, execution_deadline FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE`
	// ShareForumActiveHandle reads the connection holding an active handle
	// and holds the claim row against a concurrent roster replacement.
	ShareForumActiveHandle = `SELECT companion_id FROM companion_active_handles WHERE workspace_id=$1 AND handle=$2 FOR SHARE`
)

// Name reads of the records a response builds.
const (
	ForumUserNames      = `SELECT id, display_name FROM users WHERE id = ANY($1::text[])`
	ForumCompanionNames = `SELECT id, name FROM companion_connections WHERE workspace_id=$1 AND id = ANY($2::text[])`
	CountForumMembers   = `SELECT count(*) FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id WHERE b.workspace_id=$1 AND u.status='active'`
	ListForumMembers    = `SELECT u.id, u.display_name FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
WHERE b.workspace_id=$1 AND u.status='active' ORDER BY u.display_name COLLATE "C", u.id COLLATE "C" LIMIT $2 OFFSET $3`
)
