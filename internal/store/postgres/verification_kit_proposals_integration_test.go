package postgres

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

const kitProposalsMigrationVersion = 222

// TestVerificationKitProposalsMigrationIntegration upgrades a stored workspace, keeps the
// values that the table refuses out of it, and proves that a failed event takes
// each write back with it.
func TestVerificationKitProposalsMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, kitProposalsMigrationVersion-1)
	workspaceID := "kit-proposals-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-kits", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, kitProposalsMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	created, _, err := st.CreateVerificationKitProposal(ctx, storetest.KitProposalInput())
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("1", 64)
	for name, args := range map[string][]any{
		"digest":              {workspaceID, "vkp_a", "abc", "Scenario", "pending", "", nil},
		"scenario":            {workspaceID, "vkp_a", digest, "  ", "pending", "", nil},
		"state":               {workspaceID, "vkp_a", digest, "Scenario", "accepted", "user:a", time.Now()},
		"undecided approval":  {workspaceID, "vkp_a", digest, "Scenario", "approved", "", nil},
		"nameless approval":   {workspaceID, "vkp_a", digest, "Scenario", "approved", "", time.Now()},
		"decision on pending": {workspaceID, "vkp_a", digest, "Scenario", "pending", "user:a", time.Now()},
		"workspace":           {"missing", "vkp_a", digest, "Scenario", "pending", "", nil},
	} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO verification_kit_proposals (workspace_id, id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, kit, proposed_by, created_at, state, decided_by, decided_at) VALUES ($1, $2, 'app', 'sha', 'kit', $3, $4, 'Result', '[]', '{}', 'user:a', now(), $5, $6, $7)`, args...); err == nil {
			t.Errorf("%s: the table took the row", name)
		}
	}
	storetest.SeedKitProposalTargets(t, ctx, st)
	other := storetest.KitProposalInput()
	other.Scenario = "Another scenario."
	// A constraint refuses the event, so the event fails after the row's write.
	if _, err := st.pool.Exec(ctx, `ALTER TABLE events ADD CONSTRAINT kit_events_refused CHECK (kind NOT LIKE 'verification_kit.%') NOT VALID`); err != nil {
		t.Fatal(err)
	}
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
	st := newIdentityIntegrationStore(t, kitProposalsMigrationVersion)
	workspaceID := "kit-race-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-kits", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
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
	err = st.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var requirement core.Requirement
		var confirmed core.RequirementVersion
		if err := confirmRequirementVersionTx(ctx, tx, q, &requirement, &confirmed, "req-checkout", dropped.Version); err != nil {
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
	if err := st.pool.QueryRow(ctx, `SELECT COUNT(*) FROM events WHERE workspace_id=$1 AND kind=$2`, workspaceID, store.VerificationKitApprovedEvent).Scan(&approvals); err != nil || approvals != 0 {
		t.Fatalf("%d approval events, %v", approvals, err)
	}
}
