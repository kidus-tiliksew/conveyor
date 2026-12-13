package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// forumRace starts every fn at once and returns their errors in order. On a
// durable backend each call runs on its own pooled connection.
func forumRace(fns ...func() error) []error {
	errs := make([]error, len(fns))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = fn()
		}()
	}
	close(start)
	wg.Wait()
	return errs
}

// runForumConcurrentClaimPosts races a thread and a comment for the last
// claim post slot, from a count of two, and proves exactly one is stored and
// the other is refused with the bound, so a fourth is never stored
// (component-forum invariant 5; req-forum AC-3.4). It repeats the race on
// fresh claims so an ordering that happens to serialize does not pass alone.
func runForumConcurrentClaimPosts(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	host := f.thread(t, ctx, "Race host", store.ForumThreadInput{}).Thread
	for round := range 3 {
		session := fmt.Sprintf("race-%d", round)
		order := forumPersonClaim(t, f, f.operator, session)
		claim := &store.ForumClaim{WorkOrderID: order.ID, SessionID: session}
		f.thread(t, ctx, "first", store.ForumThreadInput{Claim: claim})
		f.comment(t, ctx, host.ID, "", "unclaimed")
		_, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: host.ID, Body: "second", Claim: claim}, nil)
		requireOK(t, err)
		errs := forumRace(
			func() error {
				_, err := st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: store.ForumDefaultSubforumIDs["general"], Title: "third", Body: "x", Claim: claim}, nil)
				return err
			},
			func() error {
				_, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: host.ID, Body: "third", Claim: claim}, nil)
				return err
			},
			func() error {
				_, err := st.CreateForumComment(f.person, store.ForumCommentInput{ThreadID: host.ID, Body: "third again", Claim: claim}, nil)
				return err
			},
		)
		stored, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				stored++
			case errors.Is(err, store.ErrForumClaimPostLimit):
				refused++
			default:
				t.Fatalf("round %d: unexpected error %v", round, err)
			}
		}
		if stored != 1 || refused != 2 {
			t.Fatalf("round %d: %d stored, %d refused, want 1 and 2", round, stored, refused)
		}
		count, err := st.CountForumClaimPosts(ctx, order.ID)
		requireOK(t, err)
		if count != 3 {
			t.Fatalf("round %d: count = %d, want 3", round, count)
		}
	}
}

// runForumConcurrentReplies races replies and an archive on one thread and
// proves the stored count, the latest activity, and that every stored reply
// was judged against the state it locked.
func runForumConcurrentReplies(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	thread := f.thread(t, ctx, "Replies", store.ForumThreadInput{}).Thread
	parent := f.comment(t, ctx, thread.ID, "", "parent").Comment
	const writers = 8
	fns := make([]func() error, 0, writers)
	for i := range writers {
		fns = append(fns, func() error {
			parentID := ""
			if i%2 == 0 {
				parentID = parent.ID
			}
			_, err := st.CreateForumComment(f.another, store.ForumCommentInput{ThreadID: thread.ID, ParentCommentID: parentID, Body: fmt.Sprintf("reply %d", i)}, nil)
			return err
		})
	}
	for _, err := range forumRace(fns...) {
		requireOK(t, err)
	}
	detail, err := st.GetForumThread(ctx, thread.ID)
	requireOK(t, err)
	page, err := st.ListForumComments(ctx, thread.ID, nil)
	requireOK(t, err)
	if detail.Thread.CommentCount != writers+1 || page.Total != writers+1 {
		t.Fatalf("comment_count %d, stored %d, want %d", detail.Thread.CommentCount, page.Total, writers+1)
	}
	latest := page.Comments[len(page.Comments)-1].CreatedAt
	if !detail.Thread.LastActivityAt.Equal(latest) {
		t.Fatalf("last activity %v, latest comment %v", detail.Thread.LastActivityAt, latest)
	}
	seen := map[int64]bool{}
	for _, comment := range page.Comments {
		at := comment.CreatedAt.UnixMicro()
		if seen[at] {
			t.Fatalf("two comments share activity time %v", comment.CreatedAt)
		}
		seen[at] = true
	}

	// Replies racing an archive are each stored before it or refused after
	// it, never stored on an archived thread.
	archived := store.ForumThreadArchived
	fns = fns[:0]
	for i := range writers {
		fns = append(fns, func() error {
			_, err := st.CreateForumComment(f.another, store.ForumCommentInput{ThreadID: thread.ID, Body: fmt.Sprintf("late %d", i)}, nil)
			if errors.Is(err, store.ErrForumThreadArchived) {
				return nil
			}
			return err
		})
	}
	fns = append(fns, func() error {
		_, err := st.UpdateForumThread(ctx, thread.ID, store.ForumThreadPatch{State: &archived})
		return err
	})
	for _, err := range forumRace(fns...) {
		requireOK(t, err)
	}
	final, err := st.GetForumThread(ctx, thread.ID)
	requireOK(t, err)
	stored, err := st.ListForumComments(ctx, thread.ID, nil)
	requireOK(t, err)
	if final.Thread.CommentCount != stored.Total || final.Thread.State != store.ForumThreadArchived {
		t.Fatalf("after the archive race: count %d, stored %d, state %s", final.Thread.CommentCount, stored.Total, final.Thread.State)
	}
}

// runForumConcurrentLinkCapacity races writers for the hundredth link slot
// and proves exactly one is stored and the others refused before any write.
func runForumConcurrentLinkCapacity(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	thread := f.thread(t, ctx, "Capacity", store.ForumThreadInput{}).Thread
	for i := range store.ForumMaxThreadLinks - 1 {
		_, _, err := st.AddForumThreadLink(ctx, thread.ID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: fmt.Sprintf("conveyor:held-%03d", i)})
		requireOK(t, err)
	}
	fns := make([]func() error, 0, 4)
	for i := range 4 {
		fns = append(fns, func() error {
			_, _, err := st.AddForumThreadLink(ctx, thread.ID, store.ForumLinkInput{TargetKind: store.ForumLinkRepoPath, TargetRef: fmt.Sprintf("conveyor:race-%d", i)})
			return err
		})
	}
	stored := 0
	for _, err := range forumRace(fns...) {
		switch {
		case err == nil:
			stored++
		case errors.Is(err, store.ErrForumValidation):
		default:
			t.Fatalf("unexpected error %v", err)
		}
	}
	links, err := st.ListForumThreadLinks(ctx, thread.ID)
	requireOK(t, err)
	if stored != 1 || len(links) != store.ForumMaxThreadLinks {
		t.Fatalf("%d stored, %d links, want 1 and %d", stored, len(links), store.ForumMaxThreadLinks)
	}
}

// runForumConcurrentReadMarks races read advances with replies and checks
// the stored mark before any further write (component-forum invariant 14).
//
//   - One person races replies and read advances on the same thread. Each
//     reply moves that person's mark to its own activity and each advance
//     moves it to the activity it locked, never back, so whichever operation
//     commits last, the thread reads as read for that person at once.
//   - Another person only replies while a separate reader advances. The
//     replier's own marks leave the thread read for the replier, each
//     advance the reader gets back lies within the thread's activity, and
//     the reader's stored mark never moves past the last activity or back.
func runForumConcurrentReadMarks(t *testing.T, f forumFixture) {
	st := f.Backend
	unread := func(t *testing.T, ctx context.Context, threadID string) (bool, store.ForumThread) {
		t.Helper()
		detail, err := st.GetForumThread(ctx, threadID)
		requireOK(t, err)
		if detail.Thread.HasUnread == nil {
			t.Fatal("a person's read omits has_unread")
		}
		return *detail.Thread.HasUnread, detail.Thread
	}

	// The same person replies and advances at once.
	own := f.thread(t, f.person, "Own marks", store.ForumThreadInput{}).Thread
	fns := make([]func() error, 0, 12)
	for i := range 6 {
		fns = append(fns,
			func() error {
				_, err := st.CreateForumComment(f.another, store.ForumCommentInput{ThreadID: own.ID, Body: fmt.Sprintf("own %d", i)}, nil)
				return err
			},
			func() error {
				_, err := st.AdvanceForumReadCursor(f.another, own.ID)
				return err
			})
	}
	for _, err := range forumRace(fns...) {
		requireOK(t, err)
	}
	if behind, thread := unread(t, f.another, own.ID); behind || thread.CommentCount != 6 {
		t.Fatalf("after racing own replies and advances: unread %v, %d comments", behind, thread.CommentCount)
	}

	// A separate reader advances while another person replies.
	thread := f.thread(t, f.person, "Marks", store.ForumThreadInput{}).Thread
	marks := make([]store.ForumReadCursor, 6)
	fns = fns[:0]
	for i := range 6 {
		fns = append(fns,
			func() error {
				_, err := st.CreateForumComment(f.person, store.ForumCommentInput{ThreadID: thread.ID, Body: fmt.Sprintf("r %d", i)}, nil)
				return err
			},
			func() error {
				mark, err := st.AdvanceForumReadCursor(f.another, thread.ID)
				marks[i] = mark
				return err
			})
	}
	for _, err := range forumRace(fns...) {
		requireOK(t, err)
	}
	// The replier's own replies left the thread read for the replier.
	if behind, _ := unread(t, f.person, thread.ID); behind {
		t.Fatal("the author's replies left the thread unread for the author")
	}
	_, current := unread(t, f.another, thread.ID)
	for i, mark := range marks {
		if mark.ThreadID != thread.ID || mark.LastReadAt.Before(thread.CreatedAt) || mark.LastReadAt.After(current.LastActivityAt) {
			t.Fatalf("racing advance %d returned %+v outside the thread's activity %v to %v", i, mark, thread.CreatedAt, current.LastActivityAt)
		}
	}
	// The stored mark is at least every mark an advance returned: the next
	// advance never moves it back, and it reaches the latest activity.
	caught, err := st.AdvanceForumReadCursor(f.another, thread.ID)
	requireOK(t, err)
	for i, mark := range marks {
		if caught.LastReadAt.Before(mark.LastReadAt) {
			t.Fatalf("the read mark moved back from racing advance %d: %v before %v", i, caught.LastReadAt, mark.LastReadAt)
		}
	}
	if !caught.LastReadAt.Equal(current.LastActivityAt) {
		t.Fatalf("mark %v, activity %v", caught.LastReadAt, current.LastActivityAt)
	}
	if behind, _ := unread(t, f.another, thread.ID); behind {
		t.Fatal("the reader is unread after catching up")
	}
}
