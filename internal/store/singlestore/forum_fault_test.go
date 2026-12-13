package singlestore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestForumWriteFaultsRollBackIntegration injects a database fault into a
// later step of a Forum post, after the post row is written: the link
// insert, the read mark, and the audit event of a thread, and the audit
// event of a comment after its thread counter moved. SingleStore has no
// triggers, so the fixture renames the table the step writes and restores
// it after the call. Each fault rolls the whole transaction back with no
// savepoint, so no post, link, comment, mark, counter change, or event stays,
// and no workspace notice is published; with the table restored the same
// write commits and publishes one notice (component-forum invariants 12, 14,
// and 15; component-persistence invariants 8 and 23).
func TestForumWriteFaultsRollBackIntegration(t *testing.T) {
	st := integrationStore(t)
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
	counts := func(t *testing.T) string {
		t.Helper()
		var threads, comments, links, marks, events, hostComments int
		if err := st.db.QueryRowContext(system, `SELECT
			(SELECT COUNT(*) FROM forum_threads WHERE workspace_id=?),
			(SELECT COUNT(*) FROM forum_comments WHERE workspace_id=?),
			(SELECT COUNT(*) FROM forum_thread_links WHERE workspace_id=?),
			(SELECT COUNT(*) FROM forum_read_cursors WHERE workspace_id=?),
			(SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind LIKE 'forum.%'),
			(SELECT comment_count FROM forum_threads WHERE workspace_id=? AND id=?)`, workspace, workspace, workspace, workspace, workspace, workspace, host.Thread.ID).
			Scan(&threads, &comments, &links, &marks, &events, &hostComments); err != nil {
			t.Fatal(err)
		}
		var mark, lastActivity time.Time
		if err := st.db.QueryRowContext(system, `SELECT last_read_at FROM forum_read_cursors WHERE workspace_id=? AND thread_id=? AND user_id=?`, workspace, host.Thread.ID, user.ID).Scan(&mark); err != nil {
			t.Fatal(err)
		}
		if err := st.db.QueryRowContext(system, `SELECT last_activity_at FROM forum_threads WHERE workspace_id=? AND id=?`, workspace, host.Thread.ID).Scan(&lastActivity); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("threads=%d comments=%d links=%d marks=%d events=%d host_comments=%d host_mark=%s host_activity=%s", threads, comments, links, marks, events, hostComments,
			mark.UTC().Format(time.RFC3339Nano), lastActivity.UTC().Format(time.RFC3339Nano))
	}
	rename := func(t *testing.T, from, to string) {
		t.Helper()
		if _, err := st.db.ExecContext(system, "ALTER TABLE `"+from+"` RENAME TO `"+to+"`"); err != nil {
			t.Fatal(err)
		}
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
		name, table string
		write       func(context.Context) error
	}{
		{"link_insert", "forum_thread_links", threadWithLink},
		{"read_mark", "forum_read_cursors", threadWithLink},
		{"thread_audit", "events_columnstore", threadWithLink},
		{"comment_audit_after_counter", "events_columnstore", comment},
	} {
		t.Run(c.name, func(t *testing.T) {
			drain()
			before := counts(t)
			hidden := c.table + "_forum_fault"
			rename(t, c.table, hidden)
			restored := false
			t.Cleanup(func() {
				if !restored {
					rename(t, hidden, c.table)
				}
			})
			err := c.write(person)
			rename(t, hidden, c.table)
			restored = true
			if err == nil {
				t.Fatal("the faulted write succeeded")
			}
			if after := counts(t); after != before {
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
}
