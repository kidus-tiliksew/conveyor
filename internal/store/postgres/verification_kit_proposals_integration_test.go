package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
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
