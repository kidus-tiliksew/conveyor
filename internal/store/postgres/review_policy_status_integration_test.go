package postgres

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestReviewPolicyStatusLegacyPostgresIntegration proves that PostgreSQL reads
// a policy status row whose stored payload has no author class as written by
// the workspace, and stores the class on the row's next write
// (req-delivery-and-forge AC-3.4; component-git-delivery).
func TestReviewPolicyStatusLegacyPostgresIntegration(t *testing.T) {
	const ws = "policy-status-legacy"
	st := newIdentityIntegrationStore(t, 165)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), ws), store.SystemActor())
	if err := Migrate(ctx, st.pool); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	storetest.CheckLegacyReviewPolicyStatusRows(t, storetest.Fixture{Backend: st, Context: ctx, Workspace: ws}, storetest.LegacyReviewPolicyStatusRows{
		Seed: func(t *testing.T, row core.ReviewPolicyStatus, payload []byte) {
			t.Helper()
			if _, err := st.pool.Exec(ctx, `INSERT INTO review_policy_statuses(workspace_id,task_id,head_sha,state,desired,revision,payload_json,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
				ws, row.TaskID, row.HeadSHA, string(row.State), row.Desired, row.Revision, payload, row.CreatedAt, row.UpdatedAt); err != nil {
				t.Fatal(err)
			}
		},
		Stored: func(t *testing.T, taskID, head string) []byte {
			t.Helper()
			var raw []byte
			if err := st.pool.QueryRow(ctx, `SELECT payload_json FROM review_policy_statuses WHERE workspace_id=$1 AND task_id=$2 AND head_sha=$3`, ws, taskID, head).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			return raw
		},
	})
}
