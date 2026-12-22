package singlestore

import (
	"database/sql"
	"strconv"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestReviewPolicyStatusLegacySingleStoreIntegration proves that SingleStore
// reads a policy status row whose stored payload has no author class as
// written by the workspace, and stores the class on the row's next write
// (req-delivery-and-forge AC-3.4; component-git-delivery).
func TestReviewPolicyStatusLegacySingleStoreIntegration(t *testing.T) {
	st := integrationStore(t)
	ws := "policy-status-legacy-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), ws), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	storetest.CheckLegacyReviewPolicyStatusRows(t, storetest.Fixture{Backend: st, Context: ctx, Workspace: ws}, storetest.LegacyReviewPolicyStatusRows{
		// The row commits with the claim that names its revision, as every
		// earlier writer left it.
		Seed: func(t *testing.T, row core.ReviewPolicyStatus, payload []byte) {
			t.Helper()
			if err := st.taskTx(ctx, row.TaskID, func(tx *sql.Tx) error {
				key := reviewPolicyStatusClaimKey(ctx, row.TaskID, row.HeadSHA)
				if _, err := claimKey(ctx, tx, key); err != nil {
					return err
				}
				if _, err := documentExec(ctx, tx, `INSERT INTO review_policy_statuses(workspace_id,task_id,head_sha,state,desired,revision,payload_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
					ws, row.TaskID, row.HeadSHA, string(row.State), row.Desired, row.Revision, payload, row.CreatedAt, row.UpdatedAt); err != nil {
					return err
				}
				return setClaim(ctx, tx, key, strconv.Itoa(row.Revision))
			}); err != nil {
				t.Fatal(err)
			}
		},
		Stored: func(t *testing.T, taskID, head string) []byte {
			t.Helper()
			var raw []byte
			if err := st.db.QueryRowContext(ctx, `SELECT payload_json FROM review_policy_statuses WHERE workspace_id=? AND task_id=? AND head_sha=?`, ws, taskID, head).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			return raw
		},
	})
}
