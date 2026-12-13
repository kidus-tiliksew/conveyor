package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestForumWriteFaultsRollBackIntegration injects a database fault into each
// later step of a Forum post, after the post row is written: the link
// insert, the read mark, the thread counter, and the audit event. Each
// fault rolls the whole transaction back, so no post, link, comment, mark,
// quota charge, or event stays, and no workspace notice is published; with
// the fault removed the same write commits and publishes one notice
// (component-forum invariants 5, 12, 14, and 15; component-persistence
// invariant 23). A trigger in a private schema raises the fault.
func TestForumWriteFaultsRollBackIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	workspace := "forum-fault-" + core.NewTaskID()
	system := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
	if _, err := st.CreateWorkspace(system, workspace, workspace, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo.git", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	user, err := st.ProvisionIdentityUser(system, "forum-fault-"+core.NewTaskID()+"@example.test", "Fault person")
	if err != nil {
		t.Fatal(err)
	}
	person := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorHuman})
	general := store.ForumDefaultSubforumIDs["general"]
	host, err := st.CreateForumThread(person, store.ForumThreadInput{SubforumID: general, Title: "Host", Body: "host"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	notices := st.Changes().Subscribe(workspace, changes.Workspace)
	defer notices.Close()
	drain := func() {
		for {
			select {
			case <-notices.C():
			case <-time.After(300 * time.Millisecond):
				return
			}
		}
	}
	counts := func() string {
		t.Helper()
		var threads, comments, links, marks, events, activity int
		var mark, lastActivity string
		if err := st.pool.QueryRow(t.Context(), `SELECT
			(SELECT count(*) FROM forum_threads WHERE workspace_id=$1),
			(SELECT count(*) FROM forum_comments WHERE workspace_id=$1),
			(SELECT count(*) FROM forum_thread_links WHERE workspace_id=$1),
			(SELECT count(*) FROM forum_read_cursors WHERE workspace_id=$1),
			(SELECT count(*) FROM events WHERE workspace_id=$1 AND kind LIKE 'forum.%'),
			(SELECT comment_count FROM forum_threads WHERE workspace_id=$1 AND id=$2),
			(SELECT coalesce(max(last_read_at)::text, '') FROM forum_read_cursors WHERE workspace_id=$1 AND thread_id=$2 AND user_id=$3),
			(SELECT last_activity_at::text FROM forum_threads WHERE workspace_id=$1 AND id=$2)`, workspace, host.Thread.ID, user.ID).
			Scan(&threads, &comments, &links, &marks, &events, &activity, &mark, &lastActivity); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("threads=%d comments=%d links=%d marks=%d events=%d host_comments=%d host_mark=%s host_activity=%s", threads, comments, links, marks, events, activity, mark, lastActivity)
	}
	if _, err := st.pool.Exec(t.Context(), `CREATE OR REPLACE FUNCTION forum_injected_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'injected forum fault'; END $$`); err != nil {
		t.Fatal(err)
	}
	threadWithLink := func(ctx context.Context) error {
		_, err := st.CreateForumThread(ctx, store.ForumThreadInput{SubforumID: general, Title: "Faulted", Body: "faulted",
			Links: []store.ForumLinkInput{{TargetKind: store.ForumLinkRepoPath, TargetRef: "repo:README.md"}}}, nil)
		return err
	}
	comment := func(ctx context.Context) error {
		_, err := st.CreateForumComment(ctx, store.ForumCommentInput{ThreadID: host.Thread.ID, Body: "faulted"}, nil)
		return err
	}
	for _, c := range []struct {
		name, trigger string
		write         func(context.Context) error
	}{
		{"link insert", `BEFORE INSERT ON forum_thread_links FOR EACH ROW`, threadWithLink},
		{"read mark", `BEFORE INSERT OR UPDATE ON forum_read_cursors FOR EACH ROW`, threadWithLink},
		{"read mark of a comment", `BEFORE INSERT OR UPDATE ON forum_read_cursors FOR EACH ROW`, comment},
		{"thread counter", `BEFORE UPDATE ON forum_threads FOR EACH ROW`, comment},
		{"thread audit", `BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.kind = 'forum.thread_created')`, threadWithLink},
		{"comment audit", `BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.kind = 'forum.comment_created')`, comment},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			drain()
			before := counts()
			table := strings.Fields(strings.SplitN(c.trigger, " ON ", 2)[1])[0]
			if _, err := st.pool.Exec(t.Context(), `CREATE TRIGGER forum_injected_fault `+c.trigger+` EXECUTE FUNCTION forum_injected_fault()`); err != nil {
				t.Fatal(err)
			}
			err := c.write(person)
			if _, dropErr := st.pool.Exec(t.Context(), `DROP TRIGGER forum_injected_fault ON `+table); dropErr != nil {
				t.Fatal(dropErr)
			}
			if err == nil {
				t.Fatal("the faulted write succeeded")
			}
			if strings.Contains(err.Error(), "injected forum fault") {
				t.Fatalf("the driver text reached the caller: %v", err)
			}
			if after := counts(); after != before {
				t.Fatalf("a faulted write left rows: before %s, after %s", before, after)
			}
			select {
			case n := <-notices.C():
				t.Fatalf("a rolled-back write published %+v", n)
			case <-time.After(200 * time.Millisecond):
			}
			if err := c.write(person); err != nil {
				t.Fatal(err)
			}
			select {
			case n := <-notices.C():
				if n.Workspace != workspace || n.Kind != changes.Workspace {
					t.Fatalf("notice = %+v", n)
				}
			case <-time.After(time.Second):
				t.Fatal("the committed write published no notice")
			}
		})
	}

	// A faulted claim post charges no quota.
	order := forumFaultClaim(t, st, system, user.ID)
	claim := &store.ForumClaim{WorkOrderID: order, SessionID: "fault-session"}
	if _, err := st.pool.Exec(t.Context(), `CREATE TRIGGER forum_injected_fault BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.kind = 'forum.comment_created') EXECUTE FUNCTION forum_injected_fault()`); err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateForumComment(person, store.ForumCommentInput{ThreadID: host.Thread.ID, Body: "claimed", Claim: claim}, nil)
	if _, dropErr := st.pool.Exec(t.Context(), `DROP TRIGGER forum_injected_fault ON events`); dropErr != nil {
		t.Fatal(dropErr)
	}
	if err == nil {
		t.Fatal("the faulted claim post succeeded")
	}
	count, err := st.CountForumClaimPosts(person, order)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a rolled-back claim post was counted: %d", count)
	}
	// The same claimed write commits once the fault is gone.
	if _, err := st.CreateForumComment(person, store.ForumCommentInput{ThreadID: host.Thread.ID, Body: "claimed", Claim: claim}, nil); err != nil {
		t.Fatal(err)
	}
	if count, err = st.CountForumClaimPosts(person, order); err != nil || count != 1 {
		t.Fatalf("after the retry: count %d, err %v", count, err)
	}
}

// forumFaultClaim stores a live claim of a fresh implement order by userID
// under the fault-session session and returns the order ID.
func forumFaultClaim(t *testing.T, st *Store, ctx context.Context, userID string) string {
	t.Helper()
	workspace, _ := store.WorkspaceFromContext(ctx)
	taskID := core.NewTaskID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	task := core.Task{ID: taskID, Workspace: workspace, Repo: "repo", Title: taskID, BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: taskID + "-implement-1", TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: taskID, JobID: job.ID, Stage: job.Stage, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	if _, err := storetest.CreateStageWorkOrder(ctx, st, job, order); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(userID), OwnerUserID: userID, SessionID: "fault-session", ClientToken: "fault-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	return order.ID
}
