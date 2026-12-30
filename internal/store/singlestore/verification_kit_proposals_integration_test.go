package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestVerificationKitProposalsIntegration covers what the shared cases cannot: an interrupted
// startup adds the table again, and a failed event takes each write back with it.
func TestVerificationKitProposalsIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "kit-proposals-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-kits", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec(`DROP TABLE verification_kit_proposals`)
	for range 2 {
		exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=85`)
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	created, _, err := st.CreateVerificationKitProposal(ctx, storetest.KitProposalInput())
	if err != nil {
		t.Fatal(err)
	}
	other := storetest.KitProposalInput()
	other.Scenario = "Another scenario."
	// The events table is renamed away, so each event insert fails after the
	// row's write.
	exec(`ALTER TABLE events_columnstore RENAME TO events_columnstore_away`)
	t.Cleanup(func() {
		if _, err := st.db.Exec(`ALTER TABLE events_columnstore_away RENAME TO events_columnstore`); err != nil {
			t.Error(err)
		}
	})
	if _, _, err := st.CreateVerificationKitProposal(ctx, other); err == nil {
		t.Fatal("a proposal without its event succeeded")
	}
	if _, err := st.DecideVerificationKitProposal(ctx, store.VerificationKitDecision{ProposalID: created.ID, KitDigest: created.KitDigest, State: store.VerificationKitApproved}); err == nil {
		t.Fatal("a decision without its event succeeded")
	}
	if page, err := st.ListVerificationKitProposals(ctx, store.VerificationKitProposalQuery{}); err != nil || page.Total != 1 || page.Items[0].State != store.VerificationKitPending {
		t.Fatalf("after failed events: %+v, %v", page, err)
	}
}
