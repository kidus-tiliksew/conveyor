package forum

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// CommittedPost is what AfterForumPost receives once after a fresh post
// commits (component-operator-notifications v5 invariant 19; DEC-171(4)):
// the event kind, the workspace, the thread, the comment of a reply, the
// thread title as stored, the recorded actor, the committed author record
// of the post with its display name or connection name and verified handle,
// and the resolved mentioned user IDs. It holds no body.
type CommittedPost struct {
	Kind             string
	WorkspaceID      string
	ThreadID         string
	CommentID        string
	ThreadTitle      string
	Actor            core.Actor
	Author           store.ForumAuthor
	MentionedUserIDs []string
}

// WakeupEventID is the occurrence ID of a post's wakeup: a digest of the
// workspace, the event kind, and the post ID, so a repeat of the same
// occurrence records nothing new (component-companions invariant 8).
func WakeupEventID(workspaceID, kind, postID string) string {
	sum := sha256.Sum256([]byte(workspaceID + "\x00" + kind + "\x00" + postID))
	return "forum_" + hex.EncodeToString(sum[:16])
}

// WakeupEvent builds the IDs-only Companion event of a committed post
// (component-companions v4 invariant 7; req-companion-connections AC-4.1):
// the sub-forum, thread, and comment IDs, the parent of a nested reply,
// actor_type, the verified agent handle of a Companion author, the mentioned
// agent handles, and the thread's humans_only and the sub-forum's
// max_agent_rounds at commit, false and 0 included. It never carries text, a
// person's user ID, or a secret.
func WakeupEvent(result store.ForumPostResult, handle string) store.CompanionEventInput {
	humansOnly := result.Thread.HumansOnly
	rounds := result.MaxAgentRounds
	payload := store.CompanionEventPayload{
		SubforumID: result.Thread.SubforumID, ThreadID: result.Thread.ID,
		ActorType: result.Thread.Author.ActorType, AgentHandle: handle,
		MentionedHandles: slices.Clone(result.Thread.MentionedHandles),
		HumansOnly:       &humansOnly, MaxAgentRounds: &rounds,
	}
	kind, postID := store.CompanionEventForumThreadCreated, result.Thread.ID
	if result.Kind == store.ForumPostComment && result.Comment != nil {
		kind, postID = store.CompanionEventForumCommentCreated, result.Comment.ID
		payload.CommentID = result.Comment.ID
		payload.ParentCommentID = result.Comment.ParentCommentID
		payload.ActorType = result.Comment.Author.ActorType
		payload.MentionedHandles = slices.Clone(result.Comment.MentionedHandles)
	}
	if len(payload.MentionedHandles) == 0 {
		payload.MentionedHandles = nil
	}
	return store.CompanionEventInput{EventID: WakeupEventID(result.WorkspaceID, kind, postID), EventType: kind, Payload: payload}
}

// afterPost runs the post-commit effects of a fresh post: the Companion
// wakeup and AfterForumPost, each independent of the other. Neither can
// change the committed post or the response; a failure is the effect's own
// to log (component-forum, State and failure).
func (s *Service) afterPost(ctx context.Context, principal Principal, handle string, result store.ForumPostResult) {
	if s.Emitter != nil {
		s.Emitter.Emit(ctx, result.WorkspaceID, WakeupEvent(result, handle))
	}
	if s.AfterForumPost != nil {
		post := CommittedPost{
			Kind: result.Kind, WorkspaceID: result.WorkspaceID, ThreadID: result.Thread.ID, ThreadTitle: result.Thread.Title,
			Actor: principal.actor(handle), Author: result.Thread.Author, MentionedUserIDs: slices.Clone(result.MentionedUserIDs),
		}
		if result.Comment != nil {
			post.CommentID = result.Comment.ID
			post.Author = result.Comment.Author
		}
		s.runAfterForumPost(ctx, post)
	}
}

// runAfterForumPost runs the hook and contains a panic, so a faulty hook
// never turns a committed post into an error.
func (s *Service) runAfterForumPost(ctx context.Context, post CommittedPost) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logf("forum after-post hook failed: workspace=%s thread_id=%s comment_id=%s", post.WorkspaceID, post.ThreadID, post.CommentID)
		}
	}()
	s.AfterForumPost(context.WithoutCancel(ctx), post)
}
