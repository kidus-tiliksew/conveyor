package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestReplyLinkMigrationIntegration proves migration 186
// (feature-production-feedback-people PE-2; component-persistence invariant
// 35) on a database at version 185 that holds a watcher report. The report
// keeps its environment, source, and key, and a later entry still
// deduplicates. Reports with no environment and a valid message type fit, two
// of them never collide in the unique key, and the environment foreign key
// still cascades. The taskless event check admits the two reply-link kinds
// beside every kind migration 185 admits. A second run changes nothing.
func TestReplyLinkMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 185)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "replies"), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "replies"}); err != nil {
		t.Fatal(err)
	}
	// The store writes the current columns, and this schema is older than some of
	// them, so the row goes in as that version stored it.
	environment := store.Environment{ID: "env-stored"}
	if _, err := st.pool.Exec(ctx, `INSERT INTO environments(workspace_id,id,name,name_fold,tracked_branches,github_environments,timing_window_minutes,created_by,created_at) VALUES('replies',$1,'Production',$2,'{}','[]',60,'system',now())`, environment.ID, store.EnvironmentFold("Production")); err != nil {
		t.Fatal(err)
	}
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	arrived := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	record := func() {
		t.Helper()
		if err := ingestErr(st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: arrived,
			Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash"}}})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO feedback_reports (workspace_id,id,environment_id,key_digest,problem_key,kind,summary,summary_redactions,service,occurrence_count,first_seen,last_seen,first_entry_seen,file,first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,state,in_inbox,source,source_label,actor_id,created_at)
VALUES ('replies','rpt-stored',$1,$2,'crash','error','Crash','{}'::jsonb,'',1,$3,$3,$3,'','','','','','','','open',true,'report','watcher','conveyor',$3)`, environment.ID, store.FeedbackReportKeyDigest("crash"), arrived); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Migrate(ctx, st.pool); err != nil {
			t.Fatal(err)
		}
	}
	var environmentID, source string
	var messageType *string
	if err := st.pool.QueryRow(ctx, `SELECT environment_id, source, message_type FROM feedback_reports WHERE workspace_id='replies'`).Scan(&environmentID, &source, &messageType); err != nil {
		t.Fatal(err)
	}
	if environmentID != environment.ID || source != "report" || messageType != nil {
		t.Fatalf("stored report environment=%s source=%s message_type=%v", environmentID, source, messageType)
	}
	record()
	reports, err := st.ListEnvironmentFeedbackReports(ctx, environment.ID)
	if err != nil || len(reports) != 1 || reports[0].Count != 2 {
		t.Fatalf("reports after a second entry = %+v err=%v, want one with count 2", reports, err)
	}
	insert := func(id, environment, source, messageType string) error {
		var env, kind any
		if environment != "" {
			env = environment
		}
		if messageType != "" {
			kind = messageType
		}
		_, err := st.pool.Exec(ctx, `INSERT INTO feedback_reports (workspace_id,id,environment_id,key_digest,problem_key,kind,summary,summary_redactions,service,occurrence_count,first_seen,last_seen,first_entry_seen,file,first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,state,in_inbox,source,source_label,actor_id,created_at,message_type)
VALUES ('replies',$1,$2,$3,'reply','message','Hello','{}'::jsonb,'',1,$4,$4,$4,'','','','','','','','open',true,$5,'reply_x','system',$4,$6)`,
			id, env, strings.Repeat("a", 64), arrived, source, kind)
		return err
	}
	for _, messageType := range []string{"problem", "request"} {
		if err := insert("rpt-null-"+messageType, "", "reply_link", messageType); err != nil {
			t.Fatalf("a %s report with no environment: %v", messageType, err)
		}
	}
	for name, refused := range map[string]error{
		"unknown message type": insert("rpt-bad-type", "", "reply_link", "praise"),
		"unknown source":       insert("rpt-bad-source", "", "form", "problem"),
		"unknown environment":  insert("rpt-bad-env", "env-000000-000000", "report", ""),
	} {
		if refused == nil {
			t.Fatalf("the schema admitted a report with an %s", name)
		}
	}
	for _, kind := range append([]string{store.CrateReplyLinkCreatedEvent, store.CrateReplyLinkRevokedEvent, "feedback_report.came_back", store.CrateClosedEvent, "config.updated"}, store.FeedbackReportEventKinds...) {
		if _, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,kind,actor_id,actor_role,payload_json) VALUES('replies',$1,'system','system','{}')`, kind); err != nil {
			t.Fatalf("kind %s refused: %v", kind, err)
		}
	}
	// The environment foreign key still cascades, and a report with no
	// environment stays.
	if _, err := st.pool.Exec(ctx, `DELETE FROM environments WHERE workspace_id='replies' AND id=$1`, environment.ID); err != nil {
		t.Fatal(err)
	}
	var left, withoutEnvironment int
	if err := st.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE environment_id IS NULL) FROM feedback_reports WHERE workspace_id='replies'`).Scan(&left, &withoutEnvironment); err != nil {
		t.Fatal(err)
	}
	if left != 2 || withoutEnvironment != 2 {
		t.Fatalf("after the environment delete %d reports remain, %d with no environment, want 2 and 2", left, withoutEnvironment)
	}
}

// TestReplyLinkStoredRowIntegration proves the stored row of a link: it holds
// the SHA-256 of the value and no part of the value (component-reply-links
// invariant 3; req-security-boundaries AC-2.8), and the partial unique index
// refuses a second unrevoked link for a crate (invariant 2).
func TestReplyLinkStoredRowIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "replies"), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "replies"}); err != nil {
		t.Fatal(err)
	}
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Replies"})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := st.CreateReplyLink(ctx, crate.ID)
	if err != nil {
		t.Fatal(err)
	}
	var row string
	var digest []byte
	if err := st.pool.QueryRow(ctx, `SELECT row_to_json(l)::text, digest FROM crate_reply_links l WHERE workspace_id='replies'`).Scan(&row, &digest); err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimPrefix(issued.Value, store.ReplyLinkPrefix+issued.ID+"_")
	if string(digest) != string(store.ReplyLinkDigest(issued.Value)) || strings.Contains(row, secret) || strings.Contains(row, issued.Value) {
		t.Fatalf("stored row %s holds the value or no digest of it", row)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO crate_reply_links (workspace_id, id, crate_id, digest, created_by, created_at) VALUES ('replies', 'reply_second', $1, $2, 'system', now())`,
		crate.ID, store.ReplyLinkDigest("other")); err == nil {
		t.Fatal("the schema admitted a second unrevoked link for one crate")
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO crate_reply_links (workspace_id, id, crate_id, digest, created_by, created_at) VALUES ('replies', 'reply_foreign', 'crate-000000-000000', $1, 'system', now())`,
		store.ReplyLinkDigest("foreign")); err == nil {
		t.Fatal("the schema admitted a link for a crate that does not exist")
	}
}

// ingestErr keeps the error of a report ingest write and drops the created
// report IDs, which these callers do not read.
func ingestErr(_ []string, err error) error { return err }
