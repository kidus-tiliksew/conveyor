package forum

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestWakeupEvent proves the IDs-only wakeup of a post (component-companions
// v4 invariant 7): the entity IDs, parent_comment_id only on a nested reply,
// the verified agent handle only when given, the mentioned handles, and
// humans_only and max_agent_rounds present with false and 0; and a stable
// occurrence ID per workspace, kind, and post.
func TestWakeupEvent(t *testing.T) {
	thread := store.ForumThread{ID: "fth_1", SubforumID: "default-general", Title: "secret title", Body: "secret body", Author: store.ForumAuthor{ActorType: "user", UserID: "usr_1"}, MentionedHandles: []string{"scout"},
		MentionedUsers: []store.ForumMention{{UserID: "usr_2"}}, CreatedAt: time.Now()}
	for _, c := range []struct {
		name   string
		result store.ForumPostResult
		handle string
		kind   string
		keys   []string
	}{
		{"thread", store.ForumPostResult{Kind: store.ForumPostThread, WorkspaceID: "alpha", Thread: thread, MaxAgentRounds: 0}, "", store.CompanionEventForumThreadCreated,
			[]string{"subforum_id", "thread_id", "actor_type", "mentioned_handles", "humans_only", "max_agent_rounds"}},
		{"top comment", store.ForumPostResult{Kind: store.ForumPostComment, WorkspaceID: "alpha", Thread: thread, MaxAgentRounds: 3,
			Comment: &store.ForumComment{ID: "fcm_1", ThreadID: "fth_1", Body: "reply text", Author: store.ForumAuthor{ActorType: "companion", AgentHandle: "scout"}}}, "scout", store.CompanionEventForumCommentCreated,
			[]string{"subforum_id", "thread_id", "comment_id", "actor_type", "agent_handle", "humans_only", "max_agent_rounds"}},
		{"nested reply", store.ForumPostResult{Kind: store.ForumPostComment, WorkspaceID: "alpha", Thread: thread, MaxAgentRounds: 1,
			Comment: &store.ForumComment{ID: "fcm_2", ThreadID: "fth_1", ParentCommentID: "fcm_1", Body: "nested", Author: store.ForumAuthor{ActorType: "user"}, MentionedHandles: []string{"x"}}}, "", store.CompanionEventForumCommentCreated,
			[]string{"subforum_id", "thread_id", "comment_id", "parent_comment_id", "actor_type", "mentioned_handles", "humans_only", "max_agent_rounds"}},
	} {
		event := WakeupEvent(c.result, c.handle)
		if event.EventType != c.kind || event.EventID != WakeupEvent(c.result, c.handle).EventID || !strings.HasPrefix(event.EventID, "forum_") {
			t.Fatalf("%s event = %+v", c.name, event)
		}
		if _, _, err := store.NormalizeCompanionEvent(event, time.Now()); err != nil {
			t.Fatalf("%s does not validate: %v", c.name, err)
		}
		encoded, _ := json.Marshal(event.Payload)
		var payload map[string]any
		_ = json.Unmarshal(encoded, &payload)
		if len(payload) != len(c.keys) {
			t.Fatalf("%s payload = %s", c.name, encoded)
		}
		for _, key := range c.keys {
			if _, ok := payload[key]; !ok {
				t.Fatalf("%s payload lacks %s: %s", c.name, key, encoded)
			}
		}
		for _, text := range []string{"secret", "reply text", "nested", "usr_"} {
			if strings.Contains(string(encoded), text) {
				t.Fatalf("%s payload carries %q: %s", c.name, text, encoded)
			}
		}
	}
	other := WakeupEventID("beta", store.CompanionEventForumThreadCreated, "fth_1")
	if other == WakeupEventID("alpha", store.CompanionEventForumThreadCreated, "fth_1") || len(other) > 128 {
		t.Fatalf("occurrence IDs = %s", other)
	}
}

// TestCompanionEventForumFields proves the store's checks of the four Forum
// routing fields: they validate on a Forum event, they are refused on
// another event type, a malformed handle and a round count over 100 are
// refused, and a payload without them stays readable.
func TestCompanionEventForumFields(t *testing.T) {
	no, zero, over := false, 0, 101
	ok := store.CompanionEventInput{EventType: store.CompanionEventForumCommentCreated, Payload: store.CompanionEventPayload{ParentCommentID: "fcm_1", AgentHandle: "scout", HumansOnly: &no, MaxAgentRounds: &zero}}
	if _, encoded, err := store.NormalizeCompanionEvent(ok, time.Now()); err != nil || !strings.Contains(string(encoded), `"humans_only":false`) || !strings.Contains(string(encoded), `"max_agent_rounds":0`) {
		t.Fatalf("forum event = %s %v", encoded, err)
	}
	for name, input := range map[string]store.CompanionEventInput{
		"other type":        {EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "t", HumansOnly: &no}},
		"other type handle": {EventType: store.CompanionEventWorkOrderClaimable, Payload: store.CompanionEventPayload{AgentHandle: "scout"}},
		"bad handle":        {EventType: store.CompanionEventForumThreadCreated, Payload: store.CompanionEventPayload{AgentHandle: "Not Valid"}},
		"rounds over":       {EventType: store.CompanionEventForumThreadCreated, Payload: store.CompanionEventPayload{MaxAgentRounds: &over}},
	} {
		if _, _, err := store.NormalizeCompanionEvent(input, time.Now()); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	legacy, err := store.DecodeCompanionEventPayload([]byte(`{"thread_id":"fth_1","actor_type":"user"}`))
	if err != nil || legacy.HumansOnly != nil || legacy.MaxAgentRounds != nil {
		t.Fatalf("legacy payload = %+v %v", legacy, err)
	}
	cloned := store.CloneCompanionEventPayload(ok.Payload)
	*cloned.HumansOnly = true
	if *ok.Payload.HumansOnly {
		t.Fatal("a clone shares humans_only")
	}
}

// TestAfterPostHookValue proves what AfterForumPost receives once per fresh
// post (component-operator-notifications v5 invariant 19): the kind, the
// workspace, the thread, the comment of a reply, the stored title, the
// recorded actor, the post's own committed author record, and the resolved
// mentioned user IDs, with no body. A panic in the hook is contained, and
// the hook runs with or without a Companion emitter.
func TestAfterPostHookValue(t *testing.T) {
	thread := store.ForumThread{ID: "fth_1", Title: "Release plan", Body: "secret body",
		Author: store.ForumAuthor{ActorType: store.ForumActorUser, UserID: "usr_1", DisplayName: "Ada"}}
	comment := &store.ForumComment{ID: "fcm_1", ThreadID: "fth_1", Body: "reply text",
		Author: store.ForumAuthor{ActorType: store.ForumActorCompanion, CompanionID: "cmp_1", CompanionName: "Night shift", AgentHandle: "scout"}}
	var got []CommittedPost
	service := &Service{AfterForumPost: func(_ context.Context, post CommittedPost) { got = append(got, post) }, Logf: func(string, ...any) {}}
	service.afterPost(t.Context(), Person("usr_1"), "", store.ForumPostResult{Kind: store.ForumPostThread, WorkspaceID: "alpha", Thread: thread, MentionedUserIDs: []string{"usr_2"}})
	service.afterPost(t.Context(), Companion(store.CompanionConnection{ID: "cmp_1", OwnerUserID: "usr_9"}), "scout",
		store.ForumPostResult{Kind: store.ForumPostComment, WorkspaceID: "alpha", Thread: thread, Comment: comment, MentionedUserIDs: []string{"usr_3"}})
	if len(got) != 2 {
		t.Fatalf("hook calls = %d, want 2", len(got))
	}
	first, second := got[0], got[1]
	if first.Kind != store.ForumPostThread || first.WorkspaceID != "alpha" || first.ThreadID != "fth_1" || first.CommentID != "" || first.ThreadTitle != "Release plan" ||
		first.Author.DisplayName != "Ada" || first.Actor.ID != store.UserActorID("usr_1") || len(first.MentionedUserIDs) != 1 || first.MentionedUserIDs[0] != "usr_2" {
		t.Fatalf("thread hook value = %+v", first)
	}
	if second.Kind != store.ForumPostComment || second.CommentID != "fcm_1" || second.Author.CompanionName != "Night shift" || second.Author.AgentHandle != "scout" ||
		second.Actor.CompanionID != "cmp_1" || second.Actor.OwnerUserID != "usr_9" || second.MentionedUserIDs[0] != "usr_3" {
		t.Fatalf("comment hook value = %+v", second)
	}
	encoded, _ := json.Marshal(got)
	for _, text := range []string{"secret body", "reply text"} {
		if strings.Contains(string(encoded), text) {
			t.Fatalf("the hook value carries post text %q", text)
		}
	}
	panicking := &Service{AfterForumPost: func(context.Context, CommittedPost) { panic("hook fault") }, Logf: func(string, ...any) {}}
	panicking.afterPost(t.Context(), Person("usr_1"), "", store.ForumPostResult{Kind: store.ForumPostThread, WorkspaceID: "alpha", Thread: thread})
}
