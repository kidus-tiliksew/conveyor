package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestForumWakeupsAndAfterPost proves the post-commit effects of a fresh
// post through the real Companion emitter: one IDs-only forum.thread_created
// or forum.comment_created event per post in the feed and in the signed
// webhook body, with subforum_id, thread_id, comment_id, parent_comment_id
// on a nested reply only, actor_type, the verified agent_handle, the
// mentioned agent handles, and humans_only and max_agent_rounds with false
// and 0 included; no event for a refused post; and AfterForumPost once per
// post with its inputs (req-companion-connections AC-4.1; component-companions
// invariant 7; component-forum, State and failure).
func TestForumWakeupsAndAfterPost(t *testing.T) {
	h := newForumHarness(t)
	var mu sync.Mutex
	var deliveries []queue.CompanionWebhookDeliveryArgs
	h.server.Forum.Emitter = &companions.Emitter{Store: h.st, Logf: func(string, ...any) {}, Enqueue: func(_ context.Context, _ string, args queue.CompanionWebhookDeliveryArgs) error {
		mu.Lock()
		defer mu.Unlock()
		deliveries = append(deliveries, args)
		return nil
	}}
	listener, listenerToken := h.createCompanion(h.operator(), "alpha", `{"name":"Listener","capabilities":["forum_participate"],"subscribed_event_types":["forum.thread_created","forum.comment_created"],"webhook_url":"https://hooks.example.test/forum"}`)
	_ = listener
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/subforums/default-general", `{"max_agent_rounds":0}`)

	thread := h.want(http.StatusCreated, h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"Wake","body":"Ping @scout and @`+h.users[core.WorkspaceRoleViewer]+`"}`)
	threadID := thread["id"].(string)
	top := h.comment(h.companion, threadID, map[string]any{"body": "Top from scout", "agent_handle": "scout"})
	nested := h.comment(h.tokens[core.WorkspaceRoleOperator], threadID, map[string]any{"body": "Nested", "parent_comment_id": top["id"]})
	// Refused posts emit nothing.
	h.wantError(http.StatusForbidden, "forbidden", h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x","agent_handle":"ghost"}`)
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/threads/"+threadID, `{"state":"archived"}`)
	h.wantError(http.StatusConflict, "thread_archived", h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x"}`)

	feed := h.want(http.StatusOK, listenerToken, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
	events := feed["events"].([]any)
	if len(events) != 3 {
		t.Fatalf("feed = %v", feed)
	}
	payloads := make([]map[string]any, 0, 3)
	for _, event := range events {
		payloads = append(payloads, event.(map[string]any)["payload"].(map[string]any))
	}
	requireKeys(t, "thread wakeup", payloads[0], "subforum_id", "thread_id", "actor_type", "mentioned_handles", "humans_only", "max_agent_rounds")
	if events[0].(map[string]any)["event_type"] != "forum.thread_created" || payloads[0]["thread_id"] != threadID || payloads[0]["actor_type"] != "user" ||
		payloads[0]["humans_only"] != false || payloads[0]["max_agent_rounds"] != float64(0) || payloads[0]["mentioned_handles"].([]any)[0] != "scout" {
		t.Fatalf("thread wakeup = %v", events[0])
	}
	requireKeys(t, "Companion comment wakeup", payloads[1], "subforum_id", "thread_id", "comment_id", "actor_type", "agent_handle", "humans_only", "max_agent_rounds")
	if payloads[1]["comment_id"] != top["id"] || payloads[1]["actor_type"] != "companion" || payloads[1]["agent_handle"] != "scout" {
		t.Fatalf("comment wakeup = %v", payloads[1])
	}
	requireKeys(t, "nested reply wakeup", payloads[2], "subforum_id", "thread_id", "comment_id", "parent_comment_id", "actor_type", "humans_only", "max_agent_rounds")
	if payloads[2]["comment_id"] != nested["id"] || payloads[2]["parent_comment_id"] != top["id"] {
		t.Fatalf("nested wakeup = %v", payloads[2])
	}
	raw := mustJSON(t, feed)
	for _, text := range []string{"Ping", "Top from scout", "Nested", "Wake", h.users[core.WorkspaceRoleViewer]} {
		if strings.Contains(raw, text) {
			t.Fatalf("the feed carries %q: %s", text, raw)
		}
	}
	mu.Lock()
	signed := append([]queue.CompanionWebhookDeliveryArgs{}, deliveries...)
	mu.Unlock()
	if len(signed) != 3 {
		t.Fatalf("deliveries = %d", len(signed))
	}
	var wire companions.WireEvent
	if err := json.Unmarshal(signed[2].Body, &wire); err != nil || wire.EventType != "forum.comment_created" || wire.Payload.ParentCommentID != top["id"] || strings.Contains(string(signed[2].Body), "Nested") {
		t.Fatalf("webhook body = %s err=%v", signed[2].Body, err)
	}

	posts := h.committedPosts()
	if len(posts) != 3 || posts[0].Kind != store.ForumPostThread || posts[0].CommentID != "" || posts[0].ThreadTitle != "Wake" || posts[0].Actor.ID != store.UserActorID(h.users[core.WorkspaceRoleExecutor]) ||
		len(posts[0].MentionedUserIDs) != 1 || posts[1].Kind != store.ForumPostComment || posts[1].CommentID != top["id"] || posts[1].Actor.Role != core.ActorCompanion || posts[1].Actor.AgentHandle != "scout" {
		t.Fatalf("after-post = %+v", posts)
	}

	// The same occurrence replayed records nothing new.
	result := store.ForumPostResult{Kind: store.ForumPostThread, WorkspaceID: "alpha", Thread: store.ForumThread{ID: threadID, SubforumID: "default-general", Author: store.ForumAuthor{ActorType: "user"}}}
	if h.server.Forum.Emitter.Emit(t.Context(), "alpha", forum.WakeupEvent(result, "")) {
		t.Fatal("a replayed occurrence recorded a new event")
	}
}

// failingEventStore refuses every Companion event append.
type failingEventStore struct{ store.CompanionStore }

func (failingEventStore) AppendCompanionEvent(context.Context, string, store.CompanionEventInput) (store.CompanionEvent, error) {
	return store.CompanionEvent{}, errors.New("event table unavailable")
}

// TestForumPostSurvivesAdvisoryFailures proves that a failed wakeup append,
// a failed enqueue, and a panicking AfterForumPost never change a committed
// post or its 201 (component-forum, State and failure; component-companions
// invariant 8).
func TestForumPostSurvivesAdvisoryFailures(t *testing.T) {
	h := newForumHarness(t)
	h.server.Forum.Emitter = &companions.Emitter{Store: failingEventStore{CompanionStore: h.st}, Logf: func(string, ...any) {}}
	h.server.Forum.AfterForumPost = func(context.Context, forum.CommittedPost) { panic("hook failed") }
	thread := h.thread(h.tokens[core.WorkspaceRoleExecutor], "Survives", "Body")
	h.server.Forum.Emitter = &companions.Emitter{Store: h.st, Logf: func(string, ...any) {}, Enqueue: func(context.Context, string, queue.CompanionWebhookDeliveryArgs) error {
		return errors.New("queue unavailable")
	}}
	h.createCompanion(h.operator(), "alpha", `{"name":"Hooked","capabilities":["forum_participate"],"subscribed_event_types":["forum.comment_created"],"webhook_url":"https://hooks.example.test/x"}`)
	h.comment(h.tokens[core.WorkspaceRoleExecutor], thread["id"].(string), map[string]any{"body": "Reply"})
	detail := h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/threads/"+thread["id"].(string), "")
	if len(detail["comments"].([]any)) != 1 || len(h.forumEvents("alpha")) != 2 {
		t.Fatalf("detail = %v events = %d", detail, len(h.forumEvents("alpha")))
	}
}
