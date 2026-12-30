package singlestore

import (
	"database/sql"
	"errors"
	"testing"
	"time"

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
		exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=86`)
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	created, _, err := st.CreateVerificationKitProposal(ctx, storetest.KitProposalInput())
	if err != nil {
		t.Fatal(err)
	}
	storetest.SeedKitProposalTargets(t, ctx, st)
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

// TestVerificationKitApprovalWaitsForDocumentsIntegration starts an approval
// while a confirmation that drops the pinned criterion is not committed yet. The
// approval waits, reads the new version, and refuses.
func TestVerificationKitApprovalWaitsForDocumentsIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "kit-race-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-kits", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	storetest.SeedKitProposalTargets(t, ctx, st)
	proposal, _, err := st.CreateVerificationKitProposal(ctx, storetest.KitProposalInput())
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: "req-checkout", Content: "# Checkout three", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "A buyer checks out.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.2", Statement: "Another result."}}}}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	err = st.documentTx(ctx, func(tx *sql.Tx) error {
		var requirement core.Requirement
		var confirmed core.RequirementVersion
		if err := confirmRequirementVersionTx(ctx, tx, &requirement, &confirmed, "req-checkout", dropped.Version); err != nil {
			return err
		}
		go func() {
			_, err := st.DecideVerificationKitProposal(ctx, store.VerificationKitDecision{ProposalID: proposal.ID, KitDigest: proposal.KitDigest, State: store.VerificationKitApproved})
			done <- err
		}()
		select {
		case err := <-done:
			t.Errorf("the approval did not wait for the confirmation: %v", err)
			done <- err
		case <-time.After(500 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var target *store.VerificationKitTargetError
	if err := <-done; !errors.As(err, &target) {
		t.Fatalf("approval after the confirmation: %v", err)
	}
	stored, err := st.GetVerificationKitProposal(ctx, proposal.ID)
	if err != nil || stored.State != store.VerificationKitPending {
		t.Fatalf("stored %+v, %v", stored, err)
	}
	var approvals int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind=?`, workspaceID, store.VerificationKitApprovedEvent).Scan(&approvals); err != nil || approvals != 0 {
		t.Fatalf("%d approval events, %v", approvals, err)
	}
}
