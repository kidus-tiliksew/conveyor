package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestForumSubmittedTextBounds checks the caps on submitted text at their
// exact boundaries in characters and UTF-8 bytes (component-forum
// invariants 6 and 9).
func TestForumSubmittedTextBounds(t *testing.T) {
	multibyte := strings.Repeat("é", ForumTitleMaxRunes)
	for _, c := range []struct {
		name, kind, title, body string
		ok                      bool
	}{
		{"title at 200 characters", ForumPostThread, multibyte, "b", true},
		{"title at 201 characters", ForumPostThread, multibyte + "x", "b", false},
		{"title trimmed to 200", ForumPostThread, "  " + multibyte + "  ", "b", true},
		{"blank title", ForumPostThread, "  ", "b", false},
		{"thread body at 32 KiB", ForumPostThread, "t", strings.Repeat("a", ForumThreadBodyMaxBytes), true},
		{"thread body over 32 KiB", ForumPostThread, "t", strings.Repeat("a", ForumThreadBodyMaxBytes+1), false},
		{"multibyte thread body over 32 KiB", ForumPostThread, "t", strings.Repeat("é", ForumThreadBodyMaxBytes/2) + "a", false},
		{"comment body at 16 KiB", ForumPostComment, "", strings.Repeat("a", ForumCommentBodyMaxBytes), true},
		{"comment body over 16 KiB", ForumPostComment, "", strings.Repeat("a", ForumCommentBodyMaxBytes+1), false},
		{"blank body", ForumPostComment, "", " \n\t", false},
		{"invalid UTF-8", ForumPostComment, "", "\xff", false},
		{"NUL", ForumPostComment, "", "a\x00", false},
	} {
		err := CheckForumSubmittedText(c.kind, c.title, c.body)
		if c.ok != (err == nil) || err != nil && !errors.Is(err, ErrForumValidation) {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
}

func TestForumMentionsAndLinks(t *testing.T) {
	users, handles, err := NormalizeForumMentions([]string{"u2", "u1", "u2"}, []string{"b", "a", "b"})
	if err != nil || strings.Join(users, ",") != "u2,u1" || strings.Join(handles, ",") != "b,a" {
		t.Fatalf("mentions = %v %v %v", users, handles, err)
	}
	fifty := make([]string, ForumMaxMentions)
	for i := range fifty {
		fifty[i] = fmt.Sprintf("agent-%d", i)
	}
	if err := CheckForumMentionCount(nil, fifty); err != nil {
		t.Fatalf("50 mentions: %v", err)
	}
	if err := CheckForumMentionCount([]string{"u"}, fifty); !errors.Is(err, ErrForumValidation) {
		t.Fatalf("51 mentions: %v", err)
	}
	for _, ref := range []string{"repo", ":path", "repo:", " :x"} {
		if _, err := NormalizeForumLinkInput(ForumLinkInput{TargetKind: ForumLinkRepoPath, TargetRef: ref}); !errors.Is(err, ErrForumValidation) {
			t.Errorf("repo_path %q: %v", ref, err)
		}
	}
	if _, err := NormalizeForumLinkInput(ForumLinkInput{TargetKind: ForumLinkTask, TargetRef: strings.Repeat("t", ForumTargetRefMaxBytes)}); err != nil {
		t.Fatalf("a 1,024-byte reference: %v", err)
	}
	// Capacity counts existing and new links; a held tuple adds nothing.
	existing := make([]ForumThreadLink, ForumMaxThreadLinks-1)
	for i := range existing {
		existing[i] = ForumThreadLink{TargetKind: ForumLinkRepoPath, TargetRef: fmt.Sprintf("r:%d", i), Relation: ForumRelationRelated}
	}
	now := time.Now()
	planned, err := PlanForumLinks("ws", "th", "user:u", existing, []ForumLinkTuple{{ForumLinkRepoPath, "r:0", ForumRelationRelated}, {ForumLinkTask, "t", ForumRelationOrigin}, {ForumLinkTask, "t", ForumRelationOrigin}}, now)
	if err != nil || len(planned) != 1 || planned[0].Relation != ForumRelationOrigin {
		t.Fatalf("the 100th link = %+v %v", planned, err)
	}
	existing = append(existing, planned[0])
	if _, err := PlanForumLinks("ws", "th", "user:u", existing, []ForumLinkTuple{{ForumLinkTask, "t2", ForumRelationRelated}}, now); !errors.Is(err, ErrForumValidation) {
		t.Fatalf("the 101st link: %v", err)
	}
	if planned, err := PlanForumLinks("ws", "th", "user:u", existing, []ForumLinkTuple{{ForumLinkTask, "t", ForumRelationOrigin}}, now); err != nil || len(planned) != 0 {
		t.Fatalf("a held tuple at capacity = %+v %v", planned, err)
	}
}

// TestJudgeForumClaim checks every live-claim rule of a claim-originated
// post (component-forum invariant 5).
func TestJudgeForumClaim(t *testing.T) {
	now := time.Now()
	person := core.Actor{ID: UserActorID("u1"), Role: core.ActorHuman}
	companion := core.CompanionActor("cmp_1", "owner", "")
	live := ForumClaimRow{WorkOrderID: "wo", TaskID: "task", State: core.WorkOrderClaimed, SessionID: "s", ClaimantID: core.TaskRunClaimantID("u1"), LeaseExpiresAt: now.Add(time.Minute), ExecutionDeadline: now.Add(time.Hour)}
	companionRow := live
	companionRow.ClaimantID, companionRow.CompanionID = core.TaskRunClaimantID("owner"), "cmp_1"
	claim := ForumClaim{WorkOrderID: "wo", SessionID: "s"}
	edit := func(row ForumClaimRow, fn func(*ForumClaimRow)) *ForumClaimRow {
		fn(&row)
		return &row
	}
	for _, c := range []struct {
		name  string
		actor core.Actor
		row   *ForumClaimRow
		ok    bool
	}{
		{"live person claim", person, &live, true},
		{"live Companion claim", companion, &companionRow, true},
		{"missing order", person, nil, false},
		{"another session", person, edit(live, func(r *ForumClaimRow) { r.SessionID = "other" }), false},
		{"released", person, edit(live, func(r *ForumClaimRow) { r.State = core.WorkOrderQueued }), false},
		{"expired lease", person, edit(live, func(r *ForumClaimRow) { r.LeaseExpiresAt = now }), false},
		{"passed deadline", person, edit(live, func(r *ForumClaimRow) { r.ExecutionDeadline = now.Add(-time.Second) }), false},
		{"another person", core.Actor{ID: UserActorID("u2"), Role: core.ActorHuman}, &live, false},
		{"a person on a Companion claim", core.Actor{ID: UserActorID("owner"), Role: core.ActorHuman}, &companionRow, false},
		{"a Companion on a person claim", companion, &live, false},
		{"another connection", core.CompanionActor("cmp_2", "owner", ""), &companionRow, false},
		{"system actor", core.SystemActor(), &live, false},
	} {
		err := JudgeForumClaim(c.actor, claim, c.row, now)
		if c.ok != (err == nil) || err != nil && !errors.Is(err, ErrForumForbidden) {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
}

// TestJudgeForumPostOrder checks the shared refusal order: claim, archive,
// service check, then the bound, with the count read only last.
func TestJudgeForumPostOrder(t *testing.T) {
	archivedAt := time.Now()
	counted := 0
	count := func(n int) func() (int, error) {
		return func() (int, error) { counted++; return n, nil }
	}
	humans := func(ForumPostState) error { return ErrForumThreadHumansOnly }
	thread := ForumPostState{Kind: ForumPostThread, ClaimOriginated: true}
	archived := thread
	archived.Subforum.ArchivedAt = &archivedAt
	comment := ForumPostState{Kind: ForumPostComment, ClaimOriginated: true, Thread: &ForumThread{State: ForumThreadArchived}}
	for _, c := range []struct {
		name  string
		state ForumPostState
		claim error
		check ForumPostCheck
		n     int
		want  error
	}{
		{"claim first", archived, ErrForumForbidden, humans, 3, ErrForumForbidden},
		{"archived sub-forum before the check", archived, nil, humans, 3, ErrForumSubforumArchived},
		{"archived thread before the check", comment, nil, humans, 3, ErrForumThreadArchived},
		{"check before the bound", thread, nil, humans, 3, ErrForumThreadHumansOnly},
		{"bound at three", thread, nil, nil, 3, ErrForumClaimPostLimit},
		{"two posts pass", thread, nil, nil, 2, nil},
	} {
		counted = 0
		err := JudgeForumPost(c.state, c.claim, nil, c.check, count(c.n))
		if !errors.Is(err, c.want) || c.want == nil && err != nil {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		if (c.want == ErrForumClaimPostLimit || c.want == nil) != (counted == 1) {
			t.Errorf("%s: counted %d times", c.name, counted)
		}
	}
}

func TestForumActivityAndNotices(t *testing.T) {
	previous := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	if got := ForumNextActivity(previous, previous); !got.Equal(previous.Add(time.Microsecond)) {
		t.Fatalf("equal time = %v", got)
	}
	if got := ForumNextActivity(previous, previous.Add(-time.Hour)); !got.Equal(previous.Add(time.Microsecond)) {
		t.Fatalf("an earlier clock = %v", got)
	}
	if got := ForumNextActivity(previous, previous.Add(time.Second)); !got.Equal(previous.Add(time.Second)) {
		t.Fatalf("a later clock = %v", got)
	}
	if len(ForumAuditEventKinds) != 9 {
		t.Fatalf("%d Forum audit kinds", len(ForumAuditEventKinds))
	}
	for _, kind := range ForumAuditEventKinds {
		if !WorkspaceEventRaisesNotice(kind) {
			t.Errorf("%s raises no workspace notice", kind)
		}
	}
	event := ForumAuditEvent(ForumCommentCreatedEvent, "ws", core.CompanionActor("cmp_1", "owner", "scribe"), previous, ForumEventAudit{ThreadID: "th"})
	if event.TaskID != "" || event.ActorRole != core.ActorCompanion || !strings.Contains(string(event.Payload), `"agent_handle":"scribe"`) || !strings.Contains(string(event.Payload), `"workspace_id":"ws"`) {
		t.Fatalf("audit event = %+v %s", event, event.Payload)
	}
	seeds := ForumDefaultSubforums("ws", previous)
	if len(seeds) != 4 || seeds[2].Slug != "observations" || seeds[2].MaxAgentRounds != 1 || seeds[0].MaxAgentRounds != 3 || seeds[0].Name != "Product" {
		t.Fatalf("seeds = %+v", seeds)
	}
}
