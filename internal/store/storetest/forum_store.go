package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runForum holds every backend to the Workspace Forum store contract
// (component-forum v2 invariants 2 to 5 and 9 to 15, Public surfaces, State
// and failure; req-forum v2 REQ-1, AC-2.1 to AC-2.3, AC-3.1, AC-3.2, AC-3.4,
// AC-3.6, AC-4.1; DEC-170). store.Backend embeds store.ForumStore, so every
// case calls the fixture's backend directly. Each case starts from a fresh
// fixture whose workspace was created through the backend's own workspace
// path, so the four defaults come from its seeding.
func runForum(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	for _, c := range []struct {
		name string
		run  func(*testing.T, forumFixture)
	}{
		{"DefaultSeeds", runForumDefaultSeeds},
		{"SubforumLifecycle", runForumSubforumLifecycle},
		{"ThreadsAndComments", runForumThreadsAndComments},
		{"CommentTree", runForumCommentTree},
		{"AuthorsAndMentions", runForumAuthorsAndMentions},
		{"Links", runForumLinks},
		{"ReadMarks", runForumReadMarks},
		{"ClaimPosts", runForumClaimPosts},
		{"CompanionPosts", runForumCompanionPosts},
		{"Graduation", runForumGraduation},
		{"WorkspaceScope", runForumWorkspaceScope},
		{"Members", runForumMembers},
		{"NonAuthority", runForumNonAuthority},
		{"Search", runForumSearch},
		{"Pages", runForumPages},
		{"ConcurrentClaimPosts", runForumConcurrentClaimPosts},
		{"ConcurrentReplies", runForumConcurrentReplies},
		{"ConcurrentLinkCapacity", runForumConcurrentLinkCapacity},
		{"ConcurrentReadMarks", runForumConcurrentReadMarks},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, newForumFixture(t, factory)) })
	}
}

// forumFixture is a Companion fixture with a second member, both people
// bound in the fixture workspace.
type forumFixture struct {
	companionFixture
	member  string
	person  context.Context
	another context.Context
}

func newForumFixture(t *testing.T, factory Factory) forumFixture {
	t.Helper()
	f := forumFixture{companionFixture: newCompanionFixture(t, factory)}
	f.member = f.companionFixture.member(t, f.Workspace, "member", core.WorkspaceRoleExecutor)
	f.person = f.as(f.operator)
	f.another = f.as(f.member)
	return f
}

func (f forumFixture) in(ctx context.Context, workspace string) context.Context {
	return store.WithWorkspace(ctx, workspace)
}

func (f forumFixture) companionCtx(connectionID, handle string) context.Context {
	return store.WithActor(f.Context, core.CompanionActor(connectionID, f.operator, handle))
}

func (f forumFixture) thread(t *testing.T, ctx context.Context, title string, input store.ForumThreadInput) store.ForumPostResult {
	t.Helper()
	if input.SubforumID == "" {
		input.SubforumID = store.ForumDefaultSubforumIDs["general"]
	}
	input.Title = title
	if input.Body == "" {
		input.Body = "body of " + title
	}
	result, err := f.Backend.CreateForumThread(ctx, input, nil)
	requireOK(t, err)
	return result
}

func (f forumFixture) comment(t *testing.T, ctx context.Context, threadID, parentID, body string) store.ForumPostResult {
	t.Helper()
	result, err := f.Backend.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: threadID, ParentCommentID: parentID, Body: body}, nil)
	requireOK(t, err)
	return result
}

// forumAudits returns the fixture workspace's Forum audit events, oldest
// first.
func (f forumFixture) forumAudits(t *testing.T, workspace string) []core.Event {
	t.Helper()
	events, err := f.WorkspaceEvents(store.WithWorkspace(f.Context, workspace), "forum.")
	requireOK(t, err)
	return events
}

func forumAuditOf(t *testing.T, event core.Event) store.ForumEventAudit {
	t.Helper()
	var audit store.ForumEventAudit
	requireOK(t, json.Unmarshal(event.Payload, &audit))
	return audit
}

func forumKinds(events []core.Event) []string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func requireForumErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: err = %v, want %v", what, err, want)
	}
}

// requireForumAuditCount fails unless the workspace holds exactly want Forum
// audit events, so a refused write is proven to have appended nothing.
func (f forumFixture) requireForumAuditCount(t *testing.T, what, workspace string, want int) {
	t.Helper()
	if got := len(f.forumAudits(t, workspace)); got != want {
		t.Fatalf("%s: %d Forum audit events, want %d", what, got, want)
	}
}

func boolPtr(value bool) *bool { return &value }
func intPtr(value int) *int    { return &value }

func runForumDefaultSeeds(t *testing.T, f forumFixture) {
	check := func(t *testing.T, ctx context.Context, workspace string) {
		t.Helper()
		page, err := f.Backend.ListForumSubforums(ctx, store.ForumSubforumQuery{})
		requireOK(t, err)
		if page.Total != 4 || len(page.Subforums) != 4 {
			t.Fatalf("%s seeded %d sub-forums: %+v", workspace, page.Total, page.Subforums)
		}
		want := map[string]struct {
			name   string
			rounds int
		}{"product": {"Product", 3}, "architecture": {"Architecture", 3}, "observations": {"Observations", 1}, "general": {"General", 3}}
		var ids []string
		for _, subforum := range page.Subforums {
			expected, ok := want[subforum.Slug]
			if !ok || subforum.ID != store.ForumDefaultSubforumIDs[subforum.Slug] || subforum.Name != expected.name || subforum.MaxAgentRounds != expected.rounds ||
				subforum.HumansOnly || subforum.Description != "" || subforum.Archived() || subforum.WorkspaceID != workspace {
				t.Fatalf("%s seed = %+v", workspace, subforum)
			}
			ids = append(ids, subforum.ID)
		}
		// Equal creation times order by ID (plan approval answer 1).
		if !slices.IsSorted(ids) {
			t.Fatalf("%s seeds are not in ID order: %v", workspace, ids)
		}
	}
	check(t, f.person, f.Workspace)
	// A workspace created through CreateWorkspace seeds the same four.
	other := f.otherWorkspace(t, "forum-seeds")
	check(t, f.in(f.person, other), other)
	// Seeding writes no audit event.
	f.requireForumAuditCount(t, "after seeding", f.Workspace, 0)
	// A duplicate create leaves the workspace's sub-forums unchanged,
	// including a renamed and archived default.
	renamed := "Ideas"
	_, err := f.Backend.UpdateForumSubforum(f.person, store.ForumDefaultSubforumIDs["product"], store.ForumSubforumPatch{Name: &renamed, MaxAgentRounds: intPtr(0)})
	requireOK(t, err)
	_, err = f.Backend.ArchiveForumSubforum(f.person, store.ForumDefaultSubforumIDs["general"])
	requireOK(t, err)
	if _, err := f.Backend.BootstrapWorkspaceConfig(f.Context, f.Config); err != nil {
		t.Fatal(err)
	}
	page, err := f.Backend.ListForumSubforums(f.person, store.ForumSubforumQuery{IncludeArchived: true})
	requireOK(t, err)
	if page.Total != 4 {
		t.Fatalf("bootstrap of an existing workspace changed the sub-forum count to %d", page.Total)
	}
	for _, subforum := range page.Subforums {
		switch subforum.Slug {
		case "product":
			if subforum.Name != renamed || subforum.MaxAgentRounds != 0 {
				t.Fatalf("a renamed default was reset: %+v", subforum)
			}
		case "general":
			if !subforum.Archived() {
				t.Fatalf("an archived default was reset: %+v", subforum)
			}
		}
	}
}

func runForumSubforumLifecycle(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	created, err := st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: "design-review", Name: "  Design review  "})
	requireOK(t, err)
	if !strings.HasPrefix(created.ID, store.ForumSubforumIDPrefix) || created.Name != "Design review" || created.HumansOnly || created.MaxAgentRounds != 3 || created.Description != "" || created.Archived() {
		t.Fatalf("created = %+v", created)
	}
	explicit, err := st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: "quiet", Name: "Quiet", Description: "people only", HumansOnly: boolPtr(true), MaxAgentRounds: intPtr(0)})
	requireOK(t, err)
	if !explicit.HumansOnly || explicit.MaxAgentRounds != 0 || explicit.Description != "people only" {
		t.Fatalf("explicit values = %+v", explicit)
	}
	got, err := st.GetForumSubforum(ctx, explicit.ID)
	requireOK(t, err)
	if got.ID != explicit.ID || got.MaxAgentRounds != 0 || !got.HumansOnly || !got.CreatedAt.Equal(explicit.CreatedAt) {
		t.Fatalf("read = %+v, want %+v", got, explicit)
	}
	f.requireForumAuditCount(t, "after two creates", f.Workspace, 2)

	refusals := map[string]store.ForumSubforumInput{
		"slug pattern":     {Slug: "Design", Name: "x"},
		"slug too long":    {Slug: strings.Repeat("a", 41), Name: "x"},
		"blank name":       {Slug: "blank", Name: "  "},
		"name too long":    {Slug: "long", Name: strings.Repeat("é", 121)},
		"rounds above 100": {Slug: "rounds", Name: "x", MaxAgentRounds: intPtr(101)},
		"negative rounds":  {Slug: "negative", Name: "x", MaxAgentRounds: intPtr(-1)},
		"description":      {Slug: "desc", Name: "x", Description: strings.Repeat("d", 2001)},
	}
	for name, input := range refusals {
		_, err := st.CreateForumSubforum(ctx, input)
		requireForumErr(t, name, err, store.ErrForumValidation)
	}
	// Boundary values pass.
	_, err = st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: strings.Repeat("b", 40), Name: strings.Repeat("é", 120), Description: strings.Repeat("d", 2000), MaxAgentRounds: intPtr(100)})
	requireOK(t, err)
	f.requireForumAuditCount(t, "after refusals and one boundary create", f.Workspace, 3)

	// A patch keeps omitted fields and stores an explicit false or zero.
	name := "Design reviews"
	updated, err := st.UpdateForumSubforum(ctx, created.ID, store.ForumSubforumPatch{Name: &name, MaxAgentRounds: intPtr(0)})
	requireOK(t, err)
	if updated.Name != name || updated.MaxAgentRounds != 0 || updated.Slug != created.Slug || updated.HumansOnly || updated.Description != "" {
		t.Fatalf("updated = %+v", updated)
	}
	cleared, err := st.UpdateForumSubforum(ctx, explicit.ID, store.ForumSubforumPatch{HumansOnly: boolPtr(false)})
	requireOK(t, err)
	if cleared.HumansOnly || cleared.MaxAgentRounds != 0 {
		t.Fatalf("explicit false = %+v", cleared)
	}
	_, err = st.UpdateForumSubforum(ctx, created.ID, store.ForumSubforumPatch{})
	requireForumErr(t, "empty patch", err, store.ErrForumValidation)
	// An unchanged patch writes nothing.
	_, err = st.UpdateForumSubforum(ctx, created.ID, store.ForumSubforumPatch{Name: &name})
	requireOK(t, err)
	f.requireForumAuditCount(t, "after two changing patches", f.Workspace, 5)

	archived, err := st.ArchiveForumSubforum(ctx, created.ID)
	requireOK(t, err)
	if !archived.Archived() {
		t.Fatalf("archive = %+v", archived)
	}
	again, err := st.ArchiveForumSubforum(ctx, created.ID)
	requireOK(t, err)
	if !again.ArchivedAt.Equal(*archived.ArchivedAt) {
		t.Fatalf("a repeated archive changed archived_at")
	}
	f.requireForumAuditCount(t, "after a repeated archive", f.Workspace, 6)
	// An archived slug still conflicts.
	_, err = st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: "design-review", Name: "Again"})
	requireForumErr(t, "archived slug", err, store.ErrForumSlugConflict)
	_, err = st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: "general", Name: "Again"})
	requireForumErr(t, "seeded slug", err, store.ErrForumSlugConflict)

	active, err := st.ListForumSubforums(ctx, store.ForumSubforumQuery{})
	requireOK(t, err)
	all, err := st.ListForumSubforums(ctx, store.ForumSubforumQuery{IncludeArchived: true})
	requireOK(t, err)
	if all.Total != active.Total+1 || slices.ContainsFunc(active.Subforums, func(s store.ForumSubforum) bool { return s.ID == created.ID }) {
		t.Fatalf("active %d, all %d", active.Total, all.Total)
	}
	_, err = st.GetForumSubforum(ctx, "missing")
	requireForumErr(t, "missing sub-forum", err, store.ErrNotFound)
	_, err = st.GetForumSubforum(ctx, strings.Repeat("x", 129))
	requireForumErr(t, "overlong path ID", err, store.ErrNotFound)

	kinds := forumKinds(f.forumAudits(t, f.Workspace))
	want := []string{store.ForumSubforumCreatedEvent, store.ForumSubforumCreatedEvent, store.ForumSubforumCreatedEvent, store.ForumSubforumUpdatedEvent, store.ForumSubforumUpdatedEvent, store.ForumSubforumArchivedEvent}
	if !slices.Equal(kinds, want) {
		t.Fatalf("audits = %v, want %v", kinds, want)
	}
	for _, event := range f.forumAudits(t, f.Workspace) {
		if event.TaskID != "" || event.ActorID != store.UserActorID(f.operator) || strings.Contains(string(event.Payload), "Design") {
			t.Fatalf("audit %s task=%q actor=%q payload=%s", event.Kind, event.TaskID, event.ActorID, event.Payload)
		}
	}
	// Each write requires a complete actor and a workspace.
	_, err = st.CreateForumSubforum(store.WithWorkspace(context.Background(), f.Workspace), store.ForumSubforumInput{Slug: "no-actor", Name: "x"})
	requireForumErr(t, "no actor", err, store.ErrMissingActor)
	_, err = st.ListForumSubforums(context.Background(), store.ForumSubforumQuery{})
	requireForumErr(t, "no workspace", err, store.ErrWorkspaceRequired)
}

func runForumThreadsAndComments(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	quiet, err := st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: "quiet", Name: "Quiet", HumansOnly: boolPtr(true)})
	requireOK(t, err)
	inherited := f.thread(t, ctx, "  Inherited  ", store.ForumThreadInput{SubforumID: quiet.ID})
	thread := inherited.Thread
	if !strings.HasPrefix(thread.ID, store.ForumThreadIDPrefix) || thread.Title != "Inherited" || thread.State != store.ForumThreadOpen || !thread.HumansOnly ||
		thread.CommentCount != 0 || !thread.LastActivityAt.Equal(thread.CreatedAt) || thread.SubforumID != quiet.ID || inherited.Kind != store.ForumPostThread || inherited.MaxAgentRounds != 3 {
		t.Fatalf("thread = %+v", inherited)
	}
	override := f.thread(t, ctx, "Override", store.ForumThreadInput{SubforumID: quiet.ID, HumansOnly: boolPtr(false)})
	if override.Thread.HumansOnly {
		t.Fatalf("an explicit humans_only false was not kept")
	}
	// A later sub-forum change never rewrites a thread.
	_, err = st.UpdateForumSubforum(ctx, quiet.ID, store.ForumSubforumPatch{HumansOnly: boolPtr(false)})
	requireOK(t, err)
	detail, err := st.GetForumThread(ctx, thread.ID)
	requireOK(t, err)
	if !detail.Thread.HumansOnly || detail.Thread.Body != "body of   Inherited  " || len(detail.Links) != 0 {
		t.Fatalf("detail = %+v", detail)
	}

	_, err = st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: "missing", Title: "x", Body: "y"}, nil)
	requireForumErr(t, "missing sub-forum", err, store.ErrForumValidation)
	for name, input := range map[string]store.ForumThreadInput{
		"blank title":     {SubforumID: quiet.ID, Title: " ", Body: "y"},
		"blank body":      {SubforumID: quiet.ID, Title: "x", Body: " \n"},
		"no sub-forum":    {Title: "x", Body: "y"},
		"long sub-forum":  {SubforumID: strings.Repeat("s", 129), Title: "x", Body: "y"},
		"invalid UTF-8":   {SubforumID: quiet.ID, Title: "x", Body: "\xff"},
		"NUL":             {SubforumID: quiet.ID, Title: "x", Body: "a\x00b"},
		"21 links":        {SubforumID: quiet.ID, Title: "x", Body: "y", Links: slices.Repeat([]store.ForumLinkInput{{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:a"}}, 21)},
		"half claim":      {SubforumID: quiet.ID, Title: "x", Body: "y", Claim: &store.ForumClaim{WorkOrderID: "wo"}},
		"bad link kind":   {SubforumID: quiet.ID, Title: "x", Body: "y", Links: []store.ForumLinkInput{{TargetKind: "url", TargetRef: "x"}}},
		"bad handle":      {SubforumID: quiet.ID, Title: "x", Body: "y", MentionedHandles: []string{"Bad"}},
		"51 mentions":     {SubforumID: quiet.ID, Title: "x", Body: "y", MentionedHandles: forumHandles(51)},
		"bad repo path":   {SubforumID: quiet.ID, Title: "x", Body: "y", Links: []store.ForumLinkInput{{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor"}}},
		"long target ref": {SubforumID: quiet.ID, Title: "x", Body: "y", Links: []store.ForumLinkInput{{TargetKind: store.ForumLinkTask, TargetRef: strings.Repeat("t", 1025)}}},
	} {
		_, err := st.CreateForumThread(ctx, input, nil)
		requireForumErr(t, name, err, store.ErrForumValidation)
	}
	// Redacted text crosses the store unchanged (component-forum invariants
	// 6 and 9). The submitted text passes the caps; the redacted text grows
	// past the comment cap, and the store keeps it whole with no secret.
	secret := "Fz9qP2xLw7Kd"
	redactor := redact.New([]string{secret})
	title := "ticket " + secret
	body := strings.Repeat(secret+" ", store.ForumCommentBodyMaxBytes/(len(secret)+1))
	body += strings.Repeat("a", store.ForumCommentBodyMaxBytes-len(body))
	requireOK(t, store.CheckForumSubmittedText(store.ForumPostThread, title, "thread "+secret))
	requireOK(t, store.CheckForumSubmittedText(store.ForumPostComment, "", body))
	redactedTitle, stats := redactor.Redact(title)
	redactedThreadBody, _ := redactor.Redact("thread " + secret)
	redactedBody, _ := redactor.Redact(body)
	if stats.Total() == 0 || strings.Contains(redactedTitle+redactedThreadBody+redactedBody, secret) || len(redactedBody) <= store.ForumCommentBodyMaxBytes {
		t.Fatalf("the redaction fixture removed %d values and grew the body to %d bytes", stats.Total(), len(redactedBody))
	}
	if err := store.CheckForumSubmittedText(store.ForumPostComment, "", redactedBody); !errors.Is(err, store.ErrForumValidation) {
		t.Fatalf("the redacted body is not past the submitted cap: %v", err)
	}
	redacted, err := st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: redactedTitle, Body: redactedThreadBody}, nil)
	requireOK(t, err)
	redactedReply, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: redacted.Thread.ID, Body: redactedBody}, nil)
	requireOK(t, err)
	if redacted.Thread.Title != redactedTitle || redacted.Thread.Body != redactedThreadBody || redactedReply.Comment.Body != redactedBody {
		t.Fatal("a post result changed the redacted text")
	}
	stored, err := st.GetForumThread(ctx, redacted.Thread.ID)
	requireOK(t, err)
	comments, err := st.ListForumComments(ctx, redacted.Thread.ID, nil)
	requireOK(t, err)
	listed, err := st.ListForumThreads(ctx, store.ForumThreadQuery{Q: "[REDACTED"})
	requireOK(t, err)
	if stored.Thread.Title != redactedTitle || stored.Thread.Body != redactedThreadBody || len(comments.Comments) != 1 || comments.Comments[0].Body != redactedBody ||
		listed.Total != 1 || listed.Threads[0].Title != redactedTitle {
		t.Fatal("a read changed the redacted text")
	}
	raw, err := json.Marshal([]any{stored, comments, listed, f.forumAudits(t, f.Workspace)})
	requireOK(t, err)
	if strings.Contains(string(raw), secret) {
		t.Fatal("a read or an audit holds the original secret")
	}

	// Fifty mentions pass.
	fifty := f.thread(t, ctx, "Fifty", store.ForumThreadInput{MentionedHandles: forumHandles(49), MentionedUserIDs: []string{f.member, f.member}})
	if len(fifty.Thread.MentionedHandles) != 49 || len(fifty.Thread.MentionedUsers) != 1 {
		t.Fatalf("mentions = %d handles, %d users", len(fifty.Thread.MentionedHandles), len(fifty.Thread.MentionedUsers))
	}

	archivedSub, err := st.CreateForumSubforum(ctx, store.ForumSubforumInput{Slug: "old", Name: "Old"})
	requireOK(t, err)
	kept := f.thread(t, ctx, "Kept", store.ForumThreadInput{SubforumID: archivedSub.ID})
	_, err = st.ArchiveForumSubforum(ctx, archivedSub.ID)
	requireOK(t, err)
	before := len(f.forumAudits(t, f.Workspace))
	_, err = st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: archivedSub.ID, Title: "x", Body: "y"}, nil)
	requireForumErr(t, "archived sub-forum", err, store.ErrForumSubforumArchived)
	// An existing thread in an archived sub-forum stays readable and takes
	// replies.
	if _, err := st.GetForumThread(ctx, kept.Thread.ID); err != nil {
		t.Fatal(err)
	}
	f.comment(t, ctx, kept.Thread.ID, "", "still open")
	f.requireForumAuditCount(t, "after an archived refusal and a reply", f.Workspace, before+1)

	// Thread patches: resolve, comment while resolved, archive, refuse,
	// reopen.
	resolved := store.ForumThreadResolved
	patched, err := st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{State: &resolved})
	requireOK(t, err)
	if patched.State != store.ForumThreadResolved {
		t.Fatalf("resolve = %+v", patched)
	}
	reply := f.comment(t, ctx, thread.ID, "", "after resolve")
	if reply.Thread.CommentCount != 1 || !reply.Thread.LastActivityAt.Equal(reply.Comment.CreatedAt) || reply.Thread.State != store.ForumThreadResolved {
		t.Fatalf("reply thread = %+v", reply.Thread)
	}
	archivedState := store.ForumThreadArchived
	_, err = st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{State: &archivedState, HumansOnly: boolPtr(false)})
	requireOK(t, err)
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, Body: "x"}, nil)
	requireForumErr(t, "archived thread", err, store.ErrForumThreadArchived)
	// The archived thread stays readable, and the service check is not
	// reached for it.
	called := false
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, Body: "x"}, func(store.ForumPostState) error { called = true; return nil })
	requireForumErr(t, "archived thread with a check", err, store.ErrForumThreadArchived)
	if called {
		t.Fatal("the service check ran before the archived refusal")
	}
	open := store.ForumThreadOpen
	reopened, err := st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{State: &open})
	requireOK(t, err)
	if reopened.State != store.ForumThreadOpen || reopened.HumansOnly {
		t.Fatalf("reopen = %+v", reopened)
	}
	_, err = st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{})
	requireForumErr(t, "empty thread patch", err, store.ErrForumValidation)
	bad := store.ForumThreadState("closed")
	_, err = st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{State: &bad})
	requireForumErr(t, "bad state", err, store.ErrForumValidation)
	_, err = st.UpdateForumThread(ctx, "missing", store.ForumThreadPatch{State: &open})
	requireForumErr(t, "missing thread", err, store.ErrNotFound)

	// The service check sees the locked state and refuses before any write.
	before = len(f.forumAudits(t, f.Workspace))
	var seen store.ForumPostState
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, Body: "x"}, func(state store.ForumPostState) error {
		seen = state
		return store.ErrForumThreadHumansOnly
	})
	requireForumErr(t, "service check", err, store.ErrForumThreadHumansOnly)
	if seen.Kind != store.ForumPostComment || seen.Thread == nil || seen.Thread.ID != thread.ID || seen.Subforum.ID != quiet.ID || seen.ClaimOriginated {
		t.Fatalf("check state = %+v", seen)
	}
	f.requireForumAuditCount(t, "after a refused check", f.Workspace, before)
	page, err := st.ListForumComments(ctx, thread.ID, nil)
	requireOK(t, err)
	if page.Total != 1 {
		t.Fatalf("a refused comment was stored: %d comments", page.Total)
	}

	// Every audit kind of this case carries IDs only.
	for _, event := range f.forumAudits(t, f.Workspace) {
		if strings.Contains(string(event.Payload), "body of") || strings.Contains(string(event.Payload), "after resolve") || event.TaskID != "" {
			t.Fatalf("audit %s carries text or a task: %s", event.Kind, event.Payload)
		}
	}
	threadEvents := 0
	for _, event := range f.forumAudits(t, f.Workspace) {
		if event.Kind == store.ForumThreadUpdatedEvent && forumAuditOf(t, event).ThreadID == thread.ID {
			threadEvents++
		}
	}
	if threadEvents != 3 {
		t.Fatalf("%d thread_updated events, want 3", threadEvents)
	}
}

func forumHandles(n int) []string {
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, fmt.Sprintf("agent-%02d", i))
	}
	return out
}

func runForumCommentTree(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	thread := f.thread(t, ctx, "Tree", store.ForumThreadInput{}).Thread
	other := f.thread(t, ctx, "Other", store.ForumThreadInput{}).Thread
	foreign := f.comment(t, ctx, other.ID, "", "elsewhere").Comment
	top := f.comment(t, ctx, thread.ID, "", "top").Comment
	if top.ParentCommentID != "" || !strings.HasPrefix(top.ID, store.ForumCommentIDPrefix) {
		t.Fatalf("top = %+v", top)
	}
	// Build a chain to depth 32.
	parent := top.ID
	for range store.ForumMaxCommentDepth - 1 {
		parent = f.comment(t, ctx, thread.ID, parent, "deeper").Comment.ID
	}
	before := len(f.forumAudits(t, f.Workspace))
	_, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, ParentCommentID: parent, Body: "33"}, nil)
	requireForumErr(t, "depth 33", err, store.ErrForumValidation)
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, ParentCommentID: foreign.ID, Body: "x"}, nil)
	requireForumErr(t, "parent of another thread", err, store.ErrForumValidation)
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, ParentCommentID: "missing", Body: "x"}, nil)
	requireForumErr(t, "missing parent", err, store.ErrForumValidation)
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: thread.ID, ParentCommentID: strings.Repeat("p", 129), Body: "x"}, nil)
	requireForumErr(t, "overlong parent", err, store.ErrForumValidation)
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: "missing", Body: "x"}, nil)
	requireForumErr(t, "missing thread", err, store.ErrNotFound)
	f.requireForumAuditCount(t, "after refused replies", f.Workspace, before)

	page, err := st.ListForumComments(ctx, thread.ID, nil)
	requireOK(t, err)
	if page.Total != store.ForumMaxCommentDepth || len(page.Comments) != store.ForumMaxCommentDepth {
		t.Fatalf("comments = %d", page.Total)
	}
	for i, comment := range page.Comments {
		if i == 0 && comment.ParentCommentID != "" || i > 0 && comment.ParentCommentID != page.Comments[i-1].ID {
			t.Fatalf("comment %d parent = %q", i, comment.ParentCommentID)
		}
		if i > 0 && !comment.CreatedAt.After(page.Comments[i-1].CreatedAt) {
			t.Fatalf("comment %d time did not move forward", i)
		}
	}
	// A page split keeps each parent ID even when the parent is on an
	// earlier page.
	split, err := st.ListForumComments(ctx, thread.ID, &store.PageQuery{Limit: 5, Offset: 10})
	requireOK(t, err)
	if split.Total != store.ForumMaxCommentDepth || len(split.Comments) != 5 || split.Comments[0].ParentCommentID != page.Comments[9].ID {
		t.Fatalf("split page = %d comments, first parent %q", len(split.Comments), split.Comments[0].ParentCommentID)
	}
	detail, err := st.GetForumThread(ctx, thread.ID)
	requireOK(t, err)
	if detail.Thread.CommentCount != store.ForumMaxCommentDepth || !detail.Thread.LastActivityAt.Equal(page.Comments[len(page.Comments)-1].CreatedAt) {
		t.Fatalf("thread after replies = %+v", detail.Thread)
	}
}

func runForumAuthorsAndMentions(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	result := f.thread(t, ctx, "Authors", store.ForumThreadInput{MentionedUserIDs: []string{f.member, f.operator, f.member}, MentionedHandles: []string{"reviewer", "reviewer"}})
	author := result.Thread.Author
	if author.ActorType != store.ForumActorUser || author.UserID != f.operator || author.DisplayName != "Companion operator" || author.CompanionID != "" || author.ActorID != store.UserActorID(f.operator) {
		t.Fatalf("person author = %+v", author)
	}
	if len(result.Thread.MentionedUsers) != 2 || result.Thread.MentionedUsers[0].UserID != f.member || result.Thread.MentionedUsers[0].DisplayName != "Companion member" ||
		!slices.Equal(result.Thread.MentionedHandles, []string{"reviewer"}) || !slices.Equal(result.MentionedUserIDs, []string{f.member, f.operator}) {
		t.Fatalf("mentions = %+v %v %v", result.Thread.MentionedUsers, result.Thread.MentionedHandles, result.MentionedUserIDs)
	}
	reply, err := st.CreateForumComment(f.another, store.ForumCommentInput{ThreadID: result.Thread.ID, Body: "hi", MentionedUserIDs: []string{f.operator}}, nil)
	requireOK(t, err)
	if reply.Comment.Author.UserID != f.member || reply.Comment.MentionedUsers[0].UserID != f.operator || reply.Comment.MentionedHandles == nil {
		t.Fatalf("comment = %+v", reply.Comment)
	}
	page, err := st.ListForumComments(ctx, result.Thread.ID, nil)
	requireOK(t, err)
	if page.Comments[0].Author.DisplayName != "Companion member" || page.Comments[0].MentionedUsers[0].DisplayName != "Companion operator" {
		t.Fatalf("read comment = %+v", page.Comments[0])
	}
	// A system actor does not post.
	_, err = st.CreateForumThread(f.Context, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "x", Body: "y"}, nil)
	requireForumErr(t, "system actor", err, store.ErrForumValidation)
	// A person's actor never carries a handle.
	withHandle := store.WithActor(f.Context, store.Actor{ID: store.UserActorID(f.operator), Role: core.ActorHuman, AgentHandle: "reviewer"})
	_, err = st.CreateForumThread(withHandle, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "x", Body: "y"}, nil)
	requireForumErr(t, "a person's handle", err, store.ErrForumForbidden)
}

func runForumLinks(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	task := newAggregateTask(t, f.Fixture)
	thread := f.thread(t, ctx, "Links", store.ForumThreadInput{Links: []store.ForumLinkInput{
		{TargetKind: store.ForumLinkTask, TargetRef: task.ID},
		{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:internal/store/forum_store.go"},
		{TargetKind: store.ForumLinkTask, TargetRef: task.ID},
	}})
	if len(thread.Links) != 2 || thread.Links[0].Relation != store.ForumRelationRelated || thread.Links[0].CreatedBy != store.UserActorID(f.operator) {
		t.Fatalf("initial links = %+v", thread.Links)
	}
	// Several initial links share one creation time; the create result,
	// the detail read, and the link list all return them in ID order.
	several := f.thread(t, ctx, "Several", store.ForumThreadInput{Links: []store.ForumLinkInput{
		{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:d"}, {TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:a"},
		{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:c"}, {TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:b"},
		{TargetKind: store.ForumLinkTask, TargetRef: task.ID},
	}})
	linkIDs := func(links []store.ForumThreadLink) []string {
		ids := make([]string, 0, len(links))
		for _, link := range links {
			ids = append(ids, link.ID)
		}
		return ids
	}
	createdIDs := linkIDs(several.Links)
	if len(createdIDs) != 5 || !slices.IsSorted(createdIDs) {
		t.Fatalf("created links are not in ID order: %v", createdIDs)
	}
	severalDetail, err := st.GetForumThread(ctx, several.Thread.ID)
	requireOK(t, err)
	severalList, err := st.ListForumThreadLinks(ctx, several.Thread.ID)
	requireOK(t, err)
	if !slices.Equal(linkIDs(severalDetail.Links), createdIDs) || !slices.Equal(linkIDs(severalList), createdIDs) {
		t.Fatalf("link orders differ: created %v, detail %v, list %v", createdIDs, linkIDs(severalDetail.Links), linkIDs(severalList))
	}
	if audit := forumAuditOf(t, f.forumAudits(t, f.Workspace)[1]); !slices.Equal(audit.LinkIDs, createdIDs) {
		t.Fatalf("the audit lists %v, want %v", audit.LinkIDs, createdIDs)
	}
	// The initial links ride on forum.thread_created.
	audits := f.forumAudits(t, f.Workspace)
	if len(audits) != 2 || audits[0].Kind != store.ForumThreadCreatedEvent || len(forumAuditOf(t, audits[0]).LinkIDs) != 2 {
		t.Fatalf("thread audit = %v", forumKinds(audits))
	}
	threadID := thread.Thread.ID
	for name, link := range map[string]store.ForumLinkInput{
		"missing task":        {TargetKind: store.ForumLinkTask, TargetRef: "missing-task"},
		"missing requirement": {TargetKind: store.ForumLinkRequirement, TargetRef: "req-missing"},
		"missing design":      {TargetKind: store.ForumLinkSystemDesign, TargetRef: "component-missing"},
		"missing decision":    {TargetKind: store.ForumLinkDecision, TargetRef: "DEC-99999"},
		"missing report":      {TargetKind: store.ForumLinkFeedbackReport, TargetRef: "rpt-missing"},
		"missing repository":  {TargetKind: store.ForumLinkRepoPath, TargetRef: "elsewhere:README.md"},
	} {
		_, _, err := st.AddForumThreadLink(ctx, threadID, link)
		requireForumErr(t, name, err, store.ErrForumValidation)
	}
	_, err = st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "x", Body: "y", Links: []store.ForumLinkInput{{TargetKind: store.ForumLinkTask, TargetRef: "missing-task"}}}, nil)
	requireForumErr(t, "missing initial target", err, store.ErrForumValidation)
	f.requireForumAuditCount(t, "after refused links", f.Workspace, 2)

	added, created, err := st.AddForumThreadLink(ctx, threadID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "app:web/src"})
	requireOK(t, err)
	if !created || added.Relation != store.ForumRelationRelated {
		t.Fatalf("added = %+v created=%v", added, created)
	}
	same, created, err := st.AddForumThreadLink(ctx, threadID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "app:web/src"})
	requireOK(t, err)
	if created || same.ID != added.ID {
		t.Fatalf("a repeated link = %+v created=%v", same, created)
	}
	// Byte-for-byte comparison: another case is another link.
	_, created, err = st.AddForumThreadLink(ctx, threadID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "app:Web/src"})
	requireOK(t, err)
	if !created {
		t.Fatal("a reference differing in case was treated as the same link")
	}
	got, err := st.GetForumThreadLink(ctx, threadID, added.ID)
	requireOK(t, err)
	if got.TargetRef != "app:web/src" || got.ThreadID != threadID {
		t.Fatalf("link read = %+v", got)
	}
	requireOK(t, st.RemoveForumThreadLink(ctx, threadID, added.ID))
	requireForumErr(t, "repeated removal", st.RemoveForumThreadLink(ctx, threadID, added.ID), store.ErrNotFound)
	other := f.thread(t, ctx, "Other", store.ForumThreadInput{}).Thread
	requireForumErr(t, "link of another thread", st.RemoveForumThreadLink(ctx, other.ID, thread.Links[0].ID), store.ErrNotFound)
	links, err := st.ListForumThreadLinks(ctx, threadID)
	requireOK(t, err)
	if len(links) != 3 {
		t.Fatalf("links = %+v", links)
	}
	for i := 1; i < len(links); i++ {
		if links[i].CreatedAt.Before(links[i-1].CreatedAt) || links[i].CreatedAt.Equal(links[i-1].CreatedAt) && links[i].ID < links[i-1].ID {
			t.Fatalf("links are not in creation order then ID: %+v", links)
		}
	}
	kinds := forumKinds(f.forumAudits(t, f.Workspace))
	want := []string{store.ForumThreadCreatedEvent, store.ForumThreadCreatedEvent, store.ForumLinkAddedEvent, store.ForumLinkAddedEvent, store.ForumLinkRemovedEvent, store.ForumThreadCreatedEvent}
	if !slices.Equal(kinds, want) {
		t.Fatalf("audits = %v, want %v", kinds, want)
	}

	// Capacity: a thread holds at most 100 links.
	for i := len(links); i < store.ForumMaxThreadLinks; i++ {
		_, _, err := st.AddForumThreadLink(ctx, threadID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: fmt.Sprintf("conveyor:file-%03d", i)})
		requireOK(t, err)
	}
	before := len(f.forumAudits(t, f.Workspace))
	_, _, err = st.AddForumThreadLink(ctx, threadID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:one-more"})
	requireForumErr(t, "the 101st link", err, store.ErrForumValidation)
	// A duplicate of a held link at capacity returns it unchanged.
	_, created, err = st.AddForumThreadLink(ctx, threadID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:file-099"})
	requireOK(t, err)
	if created {
		t.Fatal("a held link at capacity was stored again")
	}
	f.requireForumAuditCount(t, "at capacity", f.Workspace, before)

	// An archived thread takes no link change.
	archived := store.ForumThreadArchived
	_, err = st.UpdateForumThread(ctx, other.ID, store.ForumThreadPatch{State: &archived})
	requireOK(t, err)
	_, _, err = st.AddForumThreadLink(ctx, other.ID, store.ForumLinkInput{TargetKind: store.ForumLinkTask, TargetRef: task.ID})
	requireForumErr(t, "link on an archived thread", err, store.ErrForumThreadArchived)
}

func runForumReadMarks(t *testing.T, f forumFixture) {
	st := f.Backend
	thread := f.thread(t, f.person, "Unread", store.ForumThreadInput{}).Thread
	unread := func(ctx context.Context, threadID string) bool {
		t.Helper()
		detail, err := st.GetForumThread(ctx, threadID)
		requireOK(t, err)
		if detail.Thread.HasUnread == nil {
			t.Fatal("a person's read omits has_unread")
		}
		return *detail.Thread.HasUnread
	}
	// The author's own post is read; the other person's is unread.
	if unread(f.person, thread.ID) || !unread(f.another, thread.ID) {
		t.Fatal("the author's post read state is wrong")
	}
	list, err := st.ListForumThreads(f.another, store.ForumThreadQuery{UnreadOnly: true})
	requireOK(t, err)
	if list.Total != 1 || list.Threads[0].ID != thread.ID || list.Threads[0].Body != "" {
		t.Fatalf("unread list = %+v", list)
	}
	before := len(f.forumAudits(t, f.Workspace))
	mark, err := st.AdvanceForumReadCursor(f.another, thread.ID)
	requireOK(t, err)
	if mark.ThreadID != thread.ID || !mark.LastReadAt.Equal(thread.LastActivityAt) || unread(f.another, thread.ID) {
		t.Fatalf("mark = %+v", mark)
	}
	f.requireForumAuditCount(t, "after a read mark", f.Workspace, before)
	// A reply by the other person makes it unread for the author only.
	reply := f.comment(t, f.another, thread.ID, "", "reply")
	if !unread(f.person, thread.ID) || unread(f.another, thread.ID) {
		t.Fatal("a reply's read state is wrong")
	}
	if reply.Thread.HasUnread == nil || *reply.Thread.HasUnread {
		t.Fatalf("the replier's result = %+v", reply.Thread.HasUnread)
	}
	list, err = st.ListForumThreads(f.another, store.ForumThreadQuery{UnreadOnly: true})
	requireOK(t, err)
	if list.Total != 0 {
		t.Fatalf("unread list after reading = %+v", list)
	}
	// A repeat read never regresses the mark, and an archived thread still
	// takes a read mark.
	archived := store.ForumThreadArchived
	_, err = st.UpdateForumThread(f.person, thread.ID, store.ForumThreadPatch{State: &archived})
	requireOK(t, err)
	again, err := st.AdvanceForumReadCursor(f.person, thread.ID)
	requireOK(t, err)
	if !again.LastReadAt.Equal(reply.Comment.CreatedAt) {
		t.Fatalf("mark = %v, want %v", again.LastReadAt, reply.Comment.CreatedAt)
	}
	repeat, err := st.AdvanceForumReadCursor(f.person, thread.ID)
	requireOK(t, err)
	if !repeat.LastReadAt.Equal(again.LastReadAt) {
		t.Fatal("a repeated read moved the mark")
	}
	// A Companion has no read state.
	connection := f.create(t, "Reader", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}})
	companion := f.companionCtx(connection.ID, "")
	listed, err := st.ListForumThreads(companion, store.ForumThreadQuery{})
	requireOK(t, err)
	if listed.Total != 1 || listed.Threads[0].HasUnread != nil {
		t.Fatalf("a Companion's list = %+v", listed.Threads)
	}
	_, err = st.ListForumThreads(companion, store.ForumThreadQuery{UnreadOnly: true})
	requireForumErr(t, "a Companion's unread_only", err, store.ErrForumValidation)
	_, err = st.AdvanceForumReadCursor(companion, thread.ID)
	requireForumErr(t, "a Companion's read mark", err, store.ErrForumValidation)
	_, err = st.AdvanceForumReadCursor(f.person, "missing")
	requireForumErr(t, "a missing thread's read mark", err, store.ErrNotFound)
}

// forumPersonClaim claims a fresh implement order for userID under session.
func forumPersonClaim(t *testing.T, f forumFixture, userID, session string) core.WorkOrder {
	t.Helper()
	order := newAggregateOrder(t, f.Fixture)
	claimed, err := ClaimWorkOrder(f.Context, f.Backend, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(userID), OwnerUserID: userID, SessionID: session, ClientToken: session + "-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	return claimed
}

func runForumClaimPosts(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	order := forumPersonClaim(t, f, f.operator, "forum-claim")
	claim := &store.ForumClaim{WorkOrderID: order.ID, SessionID: "forum-claim"}
	first := f.thread(t, ctx, "Claimed", store.ForumThreadInput{Claim: claim})
	if first.Thread.OriginWorkOrderID != order.ID || len(first.Links) != 1 || first.Links[0].Relation != store.ForumRelationOrigin || first.Links[0].TargetRef != order.TaskID {
		t.Fatalf("claimed thread = %+v links=%+v", first.Thread, first.Links)
	}
	// Refusals before the bound charge nothing.
	for name, c := range map[string]*store.ForumClaim{
		"wrong session":    {WorkOrderID: order.ID, SessionID: "other"},
		"missing order":    {WorkOrderID: "missing-order", SessionID: "forum-claim"},
		"overlong session": nil,
	} {
		if c == nil {
			continue
		}
		_, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: first.Thread.ID, Body: "x", Claim: c}, nil)
		requireForumErr(t, name, err, store.ErrForumForbidden)
	}
	_, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: first.Thread.ID, Body: "x", Claim: &store.ForumClaim{WorkOrderID: order.ID, SessionID: strings.Repeat("s", 257)}}, nil)
	requireForumErr(t, "overlong session", err, store.ErrForumValidation)
	// Another person cannot use the claim.
	_, err = st.CreateForumComment(f.another, store.ForumCommentInput{ThreadID: first.Thread.ID, Body: "x", Claim: claim}, nil)
	requireForumErr(t, "another person", err, store.ErrForumForbidden)
	// A refused service check charges nothing.
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: first.Thread.ID, Body: "x", Claim: claim}, func(state store.ForumPostState) error {
		if !state.ClaimOriginated || state.ClaimTaskID != order.TaskID {
			t.Errorf("claim state = %+v", state)
		}
		return store.ErrForumThreadHumansOnly
	})
	requireForumErr(t, "refused check", err, store.ErrForumThreadHumansOnly)
	count, err := st.CountForumClaimPosts(ctx, order.ID)
	requireOK(t, err)
	if count != 1 {
		t.Fatalf("count = %d after refusals", count)
	}
	// A post without a claim is not counted.
	f.comment(t, ctx, first.Thread.ID, "", "unclaimed")
	reply, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: first.Thread.ID, Body: "claimed reply", Claim: claim}, nil)
	requireOK(t, err)
	if reply.Comment.OriginWorkOrderID != order.ID || len(reply.Links) != 0 {
		t.Fatalf("a reply on a thread that holds the origin link added %+v", reply.Links)
	}
	// A claim post on another thread adds that thread's origin link.
	other := f.thread(t, ctx, "Other", store.ForumThreadInput{}).Thread
	third, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: other.ID, Body: "third", Claim: claim}, nil)
	requireOK(t, err)
	if len(third.Links) != 1 || third.Links[0].Relation != store.ForumRelationOrigin {
		t.Fatalf("third links = %+v", third.Links)
	}
	before := len(f.forumAudits(t, f.Workspace))
	_, err = st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "fourth", Body: "y", Claim: claim}, nil)
	requireForumErr(t, "the fourth thread", err, store.ErrForumClaimPostLimit)
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: other.ID, Body: "fourth", Claim: claim}, nil)
	requireForumErr(t, "the fourth comment", err, store.ErrForumClaimPostLimit)
	f.requireForumAuditCount(t, "after the bound", f.Workspace, before)
	count, err = st.CountForumClaimPosts(ctx, order.ID)
	requireOK(t, err)
	if count != 3 {
		t.Fatalf("count = %d, want 3", count)
	}
	// The bound outlives the thread state: an archived thread's post still
	// counts. Posts without a claim are not bounded.
	archived := store.ForumThreadArchived
	_, err = st.UpdateForumThread(ctx, other.ID, store.ForumThreadPatch{State: &archived})
	requireOK(t, err)
	count, err = st.CountForumClaimPosts(ctx, order.ID)
	requireOK(t, err)
	if count != 3 {
		t.Fatalf("count after archive = %d", count)
	}
	f.comment(t, ctx, first.Thread.ID, "", "free")

	// A released claim is not live.
	released := forumPersonClaim(t, f, f.operator, "forum-released")
	_, err = ReleaseWorkerClaim(f.Context, st, released.ID, "worker", core.WorkOrderRelease{SessionID: "forum-released", Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	_, err = st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "x", Body: "y", Claim: &store.ForumClaim{WorkOrderID: released.ID, SessionID: "forum-released"}}, nil)
	requireForumErr(t, "a released claim", err, store.ErrForumForbidden)
	// The session ID is never stored with a post.
	detail, err := st.GetForumThread(ctx, first.Thread.ID)
	requireOK(t, err)
	raw, err := json.Marshal(detail)
	requireOK(t, err)
	if strings.Contains(string(raw), "forum-claim") {
		t.Fatalf("a post stored the session ID: %s", raw)
	}
	for _, event := range f.forumAudits(t, f.Workspace) {
		if strings.Contains(string(event.Payload), "forum-claim") {
			t.Fatalf("an audit stored the session ID: %s", event.Payload)
		}
	}
	// The order and its task are unchanged by the posts.
	after, err := st.GetWorkOrder(f.Context, order.ID)
	requireOK(t, err)
	if after.State != core.WorkOrderClaimed || after.SessionID != order.SessionID {
		t.Fatalf("posts changed the work order: %+v", after)
	}
}

func runForumCompanionPosts(t *testing.T, f forumFixture) {
	st := f.Backend
	connection := f.create(t, "Specialist", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate, core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	_, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, connection.ID, []store.CompanionAgentInput{companionAgent("reviewer")})
	requireOK(t, err)
	other := f.create(t, "Other", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}})
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, other.ID, []store.CompanionAgentInput{companionAgent("scribe")})
	requireOK(t, err)

	ctx := f.companionCtx(connection.ID, "reviewer")
	result := f.thread(t, ctx, "From an agent", store.ForumThreadInput{MentionedHandles: []string{"scribe"}})
	author := result.Thread.Author
	if author.ActorType != store.ForumActorCompanion || author.CompanionID != connection.ID || author.CompanionName != "Specialist" || author.AgentHandle != "reviewer" ||
		author.OwnerUserID != f.operator || author.UserID != "" || result.Thread.HasUnread != nil {
		t.Fatalf("Companion author = %+v", author)
	}
	audit := forumAuditOf(t, f.forumAudits(t, f.Workspace)[0])
	if audit.ActorType != store.ForumActorCompanion || audit.CompanionID != connection.ID || audit.AgentHandle != "reviewer" {
		t.Fatalf("Companion audit = %+v", audit)
	}
	// No read mark for the owner.
	detail, err := st.GetForumThread(f.person, result.Thread.ID)
	requireOK(t, err)
	if detail.Thread.HasUnread == nil || !*detail.Thread.HasUnread {
		t.Fatal("a Companion post moved its owner's read mark")
	}
	// A handle another connection registers, or none registers, is refused.
	before := len(f.forumAudits(t, f.Workspace))
	for name, handle := range map[string]string{"another connection's handle": "scribe", "an unregistered handle": "ghost"} {
		_, err := st.CreateForumComment(f.companionCtx(connection.ID, handle), store.ForumCommentInput{ThreadID: result.Thread.ID, Body: "x"}, nil)
		requireForumErr(t, name, err, store.ErrForumForbidden)
	}
	f.requireForumAuditCount(t, "after refused handles", f.Workspace, before)
	// A post without a handle is accepted.
	plain := f.comment(t, f.companionCtx(connection.ID, ""), result.Thread.ID, "", "plain")
	if plain.Comment.Author.AgentHandle != "" || plain.Comment.Author.CompanionID != connection.ID {
		t.Fatalf("plain = %+v", plain.Comment.Author)
	}

	// A Companion claim admits only that connection.
	order := newAggregateOrder(t, f.Fixture)
	_, err = ClaimWorkOrder(f.Context, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(f.operator), SessionID: "cmp-claim", ClientToken: "cmp-claim-token", Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: f.operator, CompanionID: connection.ID, AgentHandle: "reviewer"})
	requireOK(t, err)
	claim := &store.ForumClaim{WorkOrderID: order.ID, SessionID: "cmp-claim"}
	posted, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: result.Thread.ID, Body: "claimed", Claim: claim}, nil)
	requireOK(t, err)
	if posted.Comment.OriginWorkOrderID != order.ID {
		t.Fatalf("claimed Companion post = %+v", posted.Comment)
	}
	_, err = st.CreateForumComment(f.companionCtx(other.ID, ""), store.ForumCommentInput{ThreadID: result.Thread.ID, Body: "x", Claim: claim}, nil)
	requireForumErr(t, "another connection", err, store.ErrForumForbidden)
	_, err = st.CreateForumComment(f.person, store.ForumCommentInput{ThreadID: result.Thread.ID, Body: "x", Claim: claim}, nil)
	requireForumErr(t, "the owner on a Companion claim", err, store.ErrForumForbidden)
	// The connection's current name shows after a rename and a revocation.
	name := "Renamed specialist"
	_, err = st.UpdateCompanionConnection(f.ctx, f.Workspace, connection.ID, store.CompanionConnectionUpdate{Name: &name})
	requireOK(t, err)
	_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, connection.ID)
	requireOK(t, err)
	page, err := st.ListForumThreads(f.person, store.ForumThreadQuery{})
	requireOK(t, err)
	if page.Threads[0].Author.CompanionName != name {
		t.Fatalf("author name after rename = %q", page.Threads[0].Author.CompanionName)
	}
	// A revoked connection no longer registers its handle.
	_, err = st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: result.Thread.ID, Body: "x"}, nil)
	requireForumErr(t, "a revoked connection's handle", err, store.ErrForumForbidden)
}

func runForumGraduation(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	thread := f.thread(t, ctx, "Graduate", store.ForumThreadInput{}).Thread
	_, err := st.GetForumGraduatedLink(ctx, thread.ID, "key-1")
	requireForumErr(t, "no graduation yet", err, store.ErrNotFound)
	task := newAggregateTask(t, f.Fixture)
	result, err := st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-1", TaskID: task.ID})
	requireOK(t, err)
	if !result.Created || result.Link.Relation != store.ForumRelationGraduatedTask || result.Link.IdempotencyKey != "key-1" || result.Link.TargetRef != task.ID || len(result.Detail.Links) != 1 {
		t.Fatalf("graduation = %+v", result)
	}
	got, err := st.GetForumGraduatedLink(ctx, thread.ID, "key-1")
	requireOK(t, err)
	if got.ID != result.Link.ID {
		t.Fatalf("lookup = %+v", got)
	}
	// Exact byte lookup.
	_, err = st.GetForumGraduatedLink(ctx, thread.ID, "KEY-1")
	requireForumErr(t, "key in another case", err, store.ErrNotFound)
	repeat, err := st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-1", TaskID: task.ID})
	requireOK(t, err)
	if repeat.Created || repeat.Link.ID != result.Link.ID {
		t.Fatalf("repeat = %+v", repeat)
	}
	second := newAggregateTask(t, f.Fixture)
	_, err = st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-1", TaskID: second.ID})
	requireForumErr(t, "same key, another task", err, store.ErrForumIdempotencyConflict)
	again, err := st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-2", TaskID: second.ID})
	requireOK(t, err)
	if !again.Created || len(again.Detail.Links) != 2 {
		t.Fatalf("a second graduation = %+v", again)
	}
	_, err = st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-3", TaskID: "missing-task"})
	requireForumErr(t, "a missing task", err, store.ErrForumValidation)
	_, err = st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: strings.Repeat("k", 201), TaskID: task.ID})
	requireForumErr(t, "an overlong key", err, store.ErrForumValidation)
	kinds := forumKinds(f.forumAudits(t, f.Workspace))
	if !slices.Equal(kinds, []string{store.ForumThreadCreatedEvent, store.ForumThreadGraduatedEvent, store.ForumThreadGraduatedEvent}) {
		t.Fatalf("audits = %v", kinds)
	}
	// At the link limit the recheck refuses the link and keeps nothing.
	full := f.thread(t, ctx, "Full", store.ForumThreadInput{}).Thread
	for i := range store.ForumMaxThreadLinks {
		_, _, err := st.AddForumThreadLink(ctx, full.ID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: fmt.Sprintf("conveyor:f%03d", i)})
		requireOK(t, err)
	}
	_, err = st.RecordForumGraduation(ctx, full.ID, store.ForumGraduationInput{IdempotencyKey: "key-1", TaskID: task.ID})
	requireForumErr(t, "graduation at capacity", err, store.ErrForumValidation)
	_, err = st.GetForumGraduatedLink(ctx, full.ID, "key-1")
	requireForumErr(t, "no link after a refused graduation", err, store.ErrNotFound)
	// A freed slot lets the same thread, task, and key finish the
	// graduation: intake's task survives the refused link, exactly one
	// graduated_task link and one audit appear, and a repeat writes
	// nothing (plan approval answer 4; component-forum invariant 13).
	graduations := func(t *testing.T) (int, int) {
		t.Helper()
		links, err := st.ListForumThreadLinks(ctx, full.ID)
		requireOK(t, err)
		linkCount := 0
		for _, link := range links {
			if link.Relation == store.ForumRelationGraduatedTask {
				linkCount++
			}
		}
		audits := 0
		for _, event := range f.forumAudits(t, f.Workspace) {
			if event.Kind == store.ForumThreadGraduatedEvent && forumAuditOf(t, event).ThreadID == full.ID {
				audits++
			}
		}
		return linkCount, audits
	}
	if links, audits := graduations(t); links != 0 || audits != 0 {
		t.Fatalf("a refused graduation stored %d links and %d audits", links, audits)
	}
	fullLinks, err := st.ListForumThreadLinks(ctx, full.ID)
	requireOK(t, err)
	requireOK(t, st.RemoveForumThreadLink(ctx, full.ID, fullLinks[0].ID))
	retried, err := st.RecordForumGraduation(ctx, full.ID, store.ForumGraduationInput{IdempotencyKey: "key-1", TaskID: task.ID})
	requireOK(t, err)
	if !retried.Created || retried.Link.TargetRef != task.ID || retried.Link.IdempotencyKey != "key-1" || len(retried.Detail.Links) != store.ForumMaxThreadLinks {
		t.Fatalf("the retried graduation = %+v with %d links", retried.Link, len(retried.Detail.Links))
	}
	if _, err := st.GetTask(f.Context, task.ID); err != nil {
		t.Fatalf("the intake task did not survive: %v", err)
	}
	if links, audits := graduations(t); links != 1 || audits != 1 {
		t.Fatalf("after the retry: %d graduated_task links and %d audits, want 1 and 1", links, audits)
	}
	before := len(f.forumAudits(t, f.Workspace))
	repeated, err := st.RecordForumGraduation(ctx, full.ID, store.ForumGraduationInput{IdempotencyKey: "key-1", TaskID: task.ID})
	requireOK(t, err)
	if repeated.Created || repeated.Link.ID != retried.Link.ID {
		t.Fatalf("a repeat after the retry = %+v", repeated)
	}
	if links, audits := graduations(t); links != 1 || audits != 1 || len(f.forumAudits(t, f.Workspace)) != before {
		t.Fatalf("a repeat wrote: %d links, %d audits", links, audits)
	}
	archived := store.ForumThreadArchived
	_, err = st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{State: &archived})
	requireOK(t, err)
	_, err = st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-4", TaskID: task.ID})
	requireForumErr(t, "graduation of an archived thread", err, store.ErrForumThreadArchived)
	// A stored key still answers on an archived thread.
	replay, err := st.RecordForumGraduation(ctx, thread.ID, store.ForumGraduationInput{IdempotencyKey: "key-2", TaskID: second.ID})
	requireOK(t, err)
	if replay.Created {
		t.Fatal("a replay on an archived thread stored a link")
	}
}

func runForumWorkspaceScope(t *testing.T, f forumFixture) {
	st := f.Backend
	other := f.otherWorkspace(t, "forum-scope")
	f.grant(t, other, f.member, f.email(t, f.member), core.WorkspaceRoleExecutor)
	here := f.thread(t, f.person, "Here", store.ForumThreadInput{})
	comment := f.comment(t, f.person, here.Thread.ID, "", "here").Comment
	link, _, err := st.AddForumThreadLink(f.person, here.Thread.ID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:x"})
	requireOK(t, err)
	order := forumPersonClaim(t, f, f.operator, "scope-claim")
	task := newAggregateTask(t, f.Fixture)
	local, err := st.CreateForumSubforum(f.person, store.ForumSubforumInput{Slug: "local", Name: "Local"})
	requireOK(t, err)
	_, err = st.RecordForumGraduation(f.person, here.Thread.ID, store.ForumGraduationInput{IdempotencyKey: "scope", TaskID: task.ID})
	requireOK(t, err)

	elsewhere := f.in(f.person, other)
	open := store.ForumThreadOpen
	name := "x"
	for name, err := range map[string]error{
		"GetForumSubforum": func() error { _, err := st.GetForumSubforum(elsewhere, local.ID); return err }(),
		"UpdateForumSubforum": func() error {
			_, err := st.UpdateForumSubforum(elsewhere, local.ID, store.ForumSubforumPatch{Name: &name})
			return err
		}(),
		"ArchiveForumSubforum": func() error { _, err := st.ArchiveForumSubforum(elsewhere, local.ID); return err }(),
		"GetForumThread":       func() error { _, err := st.GetForumThread(elsewhere, here.Thread.ID); return err }(),
		"UpdateForumThread": func() error {
			_, err := st.UpdateForumThread(elsewhere, here.Thread.ID, store.ForumThreadPatch{State: &open})
			return err
		}(),
		"ListForumComments": func() error { _, err := st.ListForumComments(elsewhere, here.Thread.ID, nil); return err }(),
		"CreateForumComment": func() error {
			_, err := st.CreateForumComment(elsewhere, store.ForumCommentInput{ThreadID: here.Thread.ID, Body: "x"}, nil)
			return err
		}(),
		"ListForumThreadLinks": func() error { _, err := st.ListForumThreadLinks(elsewhere, here.Thread.ID); return err }(),
		"GetForumThreadLink":   func() error { _, err := st.GetForumThreadLink(elsewhere, here.Thread.ID, link.ID); return err }(),
		"AddForumThreadLink": func() error {
			_, _, err := st.AddForumThreadLink(elsewhere, here.Thread.ID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: "conveyor:y"})
			return err
		}(),
		"RemoveForumThreadLink": st.RemoveForumThreadLink(elsewhere, here.Thread.ID, link.ID),
		"GetForumGraduatedLink": func() error { _, err := st.GetForumGraduatedLink(elsewhere, here.Thread.ID, "scope"); return err }(),
		"RecordForumGraduation": func() error {
			_, err := st.RecordForumGraduation(elsewhere, here.Thread.ID, store.ForumGraduationInput{IdempotencyKey: "other", TaskID: task.ID})
			return err
		}(),
		"AdvanceForumReadCursor": func() error { _, err := st.AdvanceForumReadCursor(elsewhere, here.Thread.ID); return err }(),
	} {
		requireForumErr(t, name+" from another workspace", err, store.ErrNotFound)
	}
	// IDs from this workspace in a body are refused in the other one, and
	// nothing is written there.
	elsewhereThread := f.thread(t, elsewhere, "There", store.ForumThreadInput{})
	before := len(f.forumAudits(t, other))
	_, err = st.CreateForumThread(elsewhere, store.ForumThreadInput{SubforumID: local.ID, Title: "x", Body: "y"}, nil)
	requireForumErr(t, "a sub-forum of another workspace", err, store.ErrForumValidation)
	_, err = st.CreateForumComment(elsewhere, store.ForumCommentInput{ThreadID: elsewhereThread.Thread.ID, ParentCommentID: comment.ID, Body: "x"}, nil)
	requireForumErr(t, "a parent of another workspace", err, store.ErrForumValidation)
	_, err = st.CreateForumThread(elsewhere, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "x", Body: "y", Claim: &store.ForumClaim{WorkOrderID: order.ID, SessionID: "scope-claim"}}, nil)
	requireForumErr(t, "a claim of another workspace", err, store.ErrForumForbidden)
	_, _, err = st.AddForumThreadLink(elsewhere, elsewhereThread.Thread.ID, store.ForumLinkInput{TargetKind: store.ForumLinkTask, TargetRef: task.ID})
	requireForumErr(t, "a task of another workspace", err, store.ErrForumValidation)
	_, err = st.RecordForumGraduation(elsewhere, elsewhereThread.Thread.ID, store.ForumGraduationInput{IdempotencyKey: "scope", TaskID: task.ID})
	requireForumErr(t, "a graduation to a task of another workspace", err, store.ErrForumValidation)
	f.requireForumAuditCount(t, "the other workspace after refusals", other, before)
	// One claim-originated post in the source workspace is the control.
	f.comment(t, f.person, here.Thread.ID, "", "control")
	_, err = st.CreateForumComment(f.person, store.ForumCommentInput{ThreadID: here.Thread.ID, Body: "claimed", Claim: &store.ForumClaim{WorkOrderID: order.ID, SessionID: "scope-claim"}}, nil)
	requireOK(t, err)
	count, err := st.CountForumClaimPosts(f.person, order.ID)
	requireOK(t, err)
	if count != 1 {
		t.Fatalf("the source workspace counts %d claim posts, want 1", count)
	}
	count, err = st.CountForumClaimPosts(elsewhere, order.ID)
	requireOK(t, err)
	if count != 0 {
		t.Fatalf("another workspace counts %d claim posts", count)
	}
	threads, err := st.ListForumThreads(elsewhere, store.ForumThreadQuery{})
	requireOK(t, err)
	if threads.Total != 1 || threads.Threads[0].ID != elsewhereThread.Thread.ID {
		t.Fatalf("other workspace threads = %+v", threads)
	}
	filtered, err := st.ListForumThreads(elsewhere, store.ForumThreadQuery{SubforumID: local.ID})
	requireOK(t, err)
	if filtered.Total != 0 {
		t.Fatalf("a foreign sub-forum filter selected %d threads", filtered.Total)
	}
	subforums, err := st.ListForumSubforums(elsewhere, store.ForumSubforumQuery{IncludeArchived: true})
	requireOK(t, err)
	if subforums.Total != 4 {
		t.Fatalf("the other workspace lists %d sub-forums", subforums.Total)
	}
	// The source workspace is unchanged.
	detail, err := st.GetForumThread(f.person, here.Thread.ID)
	requireOK(t, err)
	if detail.Thread.CommentCount != 3 || len(detail.Links) != 3 || detail.Thread.State != store.ForumThreadOpen {
		t.Fatalf("the source thread changed: %+v", detail)
	}
}

func runForumMembers(t *testing.T, f forumFixture) {
	st := f.Backend
	page, err := st.ListForumMembers(f.person, nil)
	requireOK(t, err)
	if page.Total != 2 || page.Members[0].DisplayName != "Companion member" || page.Members[1].DisplayName != "Companion operator" {
		t.Fatalf("members = %+v", page)
	}
	inactive := f.companionFixture.member(t, f.Workspace, "aardvark", core.WorkspaceRoleViewer)
	deactivateUser(t, f.Fixture, f.Context, inactive)
	page, err = st.ListForumMembers(f.person, &store.PageQuery{Limit: 1, Offset: 1})
	requireOK(t, err)
	if page.Total != 2 || len(page.Members) != 1 || page.Members[0].UserID != f.operator {
		t.Fatalf("paged members = %+v", page)
	}
	raw, err := json.Marshal(page)
	requireOK(t, err)
	if strings.Contains(string(raw), "@") {
		t.Fatalf("members expose an email: %s", raw)
	}
}

func runForumNonAuthority(t *testing.T, f forumFixture) {
	st := f.Backend
	order := forumPersonClaim(t, f, f.operator, "authority")
	task, err := st.GetTask(f.Context, order.TaskID)
	requireOK(t, err)
	eventsBefore, err := st.ListEvents(f.Context, order.TaskID)
	requireOK(t, err)
	claim := &store.ForumClaim{WorkOrderID: order.ID, SessionID: "authority"}
	thread := f.thread(t, f.person, "Authority", store.ForumThreadInput{Claim: claim, Links: []store.ForumLinkInput{{TargetKind: store.ForumLinkTask, TargetRef: order.TaskID}}})
	f.comment(t, f.person, thread.Thread.ID, "", "reply")
	_, err = st.RecordForumGraduation(f.person, thread.Thread.ID, store.ForumGraduationInput{IdempotencyKey: "authority", TaskID: order.TaskID})
	requireOK(t, err)
	resolved := store.ForumThreadResolved
	_, err = st.UpdateForumThread(f.person, thread.Thread.ID, store.ForumThreadPatch{State: &resolved})
	requireOK(t, err)
	// No task event, task state, or work-order change comes from a Forum
	// write (req-forum AC-1.1, AC-1.2; component-forum invariant 1).
	eventsAfter, err := st.ListEvents(f.Context, order.TaskID)
	requireOK(t, err)
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("Forum writes appended %d task events", len(eventsAfter)-len(eventsBefore))
	}
	after, err := st.GetTask(f.Context, order.TaskID)
	requireOK(t, err)
	if after.State != task.State || after.NextStage != task.NextStage {
		t.Fatalf("Forum writes changed the task: %s/%s", after.State, after.NextStage)
	}
	for _, event := range f.forumAudits(t, f.Workspace) {
		if event.TaskID != "" || event.JobID != "" {
			t.Fatalf("Forum audit %s is task-bound", event.Kind)
		}
	}
	// The claimed order is unchanged by the posts and the graduation.
	reread, err := st.GetWorkOrder(f.Context, order.ID)
	requireOK(t, err)
	if reread.State != order.State || reread.SessionID != order.SessionID || reread.ClaimantID != order.ClaimantID || reread.CompanionID != order.CompanionID {
		t.Fatalf("Forum writes changed the claimed order: %+v", reread)
	}
	// No Forum record becomes a pending proposal.
	proposals, err := st.ListTaskContextProposals(f.Context, order.TaskID, "")
	requireOK(t, err)
	if len(proposals) != 0 {
		t.Fatalf("Forum writes proposed task context: %+v", proposals)
	}
}
