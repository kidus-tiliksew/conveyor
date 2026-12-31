package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// ageEnvironmentKey moves one environment key's stored last use back by by.
func ageEnvironmentKey(t *testing.T, ctx context.Context, st *Store, keyID string, by time.Duration) {
	t.Helper()
	tag, err := st.pool.Exec(ctx, `UPDATE environment_keys SET last_used_at=last_used_at-$3::bigint*interval '1 microsecond' WHERE workspace_id=$1 AND id=$2 AND last_used_at IS NOT NULL`, workspace(ctx), keyID, by.Microseconds())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age environment key: rows=%d err=%v", tag.RowsAffected(), err)
	}
}

// storedEnvironmentKey reads one key row: its hash apart and every other
// column as text.
func storedEnvironmentKey(t *testing.T, ctx context.Context, st *Store, keyID string) storetest.EnvironmentStoredKey {
	t.Helper()
	var stored storetest.EnvironmentStoredKey
	if err := st.pool.QueryRow(ctx, `SELECT k.key_hash, (to_jsonb(k)-'key_hash')::text FROM environment_keys k WHERE k.workspace_id=$1 AND k.id=$2`, workspace(ctx), keyID).Scan(&stored.Digest, &stored.Text); err != nil {
		t.Fatal(err)
	}
	return stored
}

// TestEnvironmentMigrationIntegration proves migration 177: the taskless
// event CHECK admits the seven environment kinds and refuses an unknown one,
// and the tables hold the active-name and hash-size rules that PostgreSQL can
// hold (component-environments invariants 3, 9, and 11; component-persistence
// invariant 22). A second run changes nothing.
func TestEnvironmentMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 124)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "environments"), store.SystemActor())
	for range 2 {
		if err := Migrate(ctx, st.pool); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "environments"}); err != nil {
		t.Fatal(err)
	}
	insertEvent := func(kind string) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,kind,actor_id,actor_role,payload_json) VALUES('environments',$1,'system','system','{}')`, kind)
		return err
	}
	for _, kind := range []string{store.EnvironmentCreatedEvent, store.EnvironmentUpdatedEvent, store.EnvironmentArchivedEvent, store.EnvironmentRestoredEvent, store.EnvironmentKeyIssuedEvent, store.EnvironmentKeyRevokedEvent, store.EnvironmentSuggestionIgnoredEvent, store.EnvironmentProposedEvent, store.EnvironmentProposalApprovedEvent, store.EnvironmentProposalRejectedEvent, store.CrateCreatedEvent, "config.updated"} {
		if err := insertEvent(kind); err != nil {
			t.Fatalf("kind %s refused: %v", kind, err)
		}
	}
	requireCode := func(err error, code, what string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code {
			t.Fatalf("%s err=%v, want SQLSTATE %s", what, err, code)
		}
	}
	requireCode(insertEvent("environment.deleted"), "23514", "an unknown environment kind")

	record, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	insert := func(id string, archived bool) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO environments(workspace_id,id,name,name_fold,tracked_branches,github_environments,timing_window_minutes,archived,created_by,created_at) VALUES('environments',$1,'production',$2,'{}','[]',60,$3,'system',now())`, id, store.EnvironmentFold("production"), archived)
		return err
	}
	requireCode(insert("env-duplicate", false), "23505", "a second active name")
	if err := insert("env-archived", true); err != nil {
		t.Fatalf("an archived name: %v", err)
	}
	_, err = st.pool.Exec(ctx, `INSERT INTO environment_keys(workspace_id,id,environment_id,label,key_hash,created_by,created_at) VALUES('environments','envkey_short',$1,'short','\x00','system',now())`, record.ID)
	requireCode(err, "23514", "a hash that is not 32 bytes")
	_, err = st.pool.Exec(ctx, `INSERT INTO environment_keys(workspace_id,id,environment_id,label,key_hash,created_by,created_at) VALUES('environments','envkey_orphan','env-missing','orphan',sha256('x'),'system',now())`)
	requireCode(err, "23503", "a key of a missing environment")
}

// TestEnvironmentAuditFailureRollsBackIntegration proves that a mutation
// whose audit event fails records nothing (component-environments invariants
// 8 and 9; component-persistence invariant 5).
func TestEnvironmentAuditFailureRollsBackIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 124)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "environments"), store.SystemActor())
	if err := Migrate(ctx, st.pool); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "environments"}); err != nil {
		t.Fatal(err)
	}
	record, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.IssueEnvironmentKey(ctx, record.ID, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `ALTER TABLE events ADD CONSTRAINT environment_audit_refused CHECK (left(kind, 12) <> 'environment.') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	archived := true
	for name, act := range map[string]func() error{
		"create": func() error {
			_, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Staging"})
			return err
		},
		"archive": func() error {
			_, err := st.UpdateEnvironment(ctx, record.ID, store.EnvironmentPatch{Archived: &archived})
			return err
		},
		"issue": func() error {
			_, err := st.IssueEnvironmentKey(ctx, record.ID, "second")
			return err
		},
		"revoke": func() error { return st.RevokeEnvironmentKey(ctx, record.ID, key.ID) },
		"ignore": func() error { return st.IgnoreEnvironmentSuggestion(ctx, "preview") },
	} {
		if err := act(); !errors.Is(err, store.ErrBackendOperation) {
			t.Fatalf("%s err=%v, want the generic store failure", name, err)
		}
	}
	records, err := st.ListEnvironmentRecords(ctx, store.EnvironmentListQuery{})
	if err != nil || len(records) != 1 || records[0].Archived || len(records[0].Keys) != 1 {
		t.Fatalf("records=%+v err=%v, want the one unarchived environment with one key", records, err)
	}
	if _, err := st.CheckEnvironmentKey(ctx, key.Value); err != nil {
		t.Fatalf("the key after a failed revocation: %v", err)
	}
	var ignored int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM environment_suggestions`).Scan(&ignored); err != nil || ignored != 0 {
		t.Fatalf("suggestion rows=%d err=%v, want none", ignored, err)
	}
}

const environmentProposalsMigrationVersion = 223

// TestEnvironmentProposalsMigrationIntegration upgrades a stored environment,
// keeps the values that the tables refuse out of them, and proves that a failed
// event takes a decision, its key, and its proposal back with it.
func TestEnvironmentProposalsMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, environmentProposalsMigrationVersion-1)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "environments"), store.Actor{ID: "user:usr-environments", Role: core.ActorHuman})
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "environments"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO environments(workspace_id,id,name,name_fold,tracked_branches,github_environments,timing_window_minutes,created_by,created_at) VALUES('environments','env-stored','Stored',$1,'{}','[]',60,'system',now())`, store.EnvironmentFold("Stored")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, environmentProposalsMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	records, err := st.ListEnvironments(ctx, store.EnvironmentListQuery{})
	if err != nil || len(records) != 1 || records[0].PreviewURL != "" || records[0].AutoFixEnabled {
		t.Fatalf("upgraded environments = %+v, %v", records, err)
	}
	var link *string
	if err := st.pool.QueryRow(ctx, `SELECT preview_url FROM environments WHERE id='env-stored'`).Scan(&link); err != nil || link != nil {
		t.Fatalf("upgraded link = %v, %v", link, err)
	}
	digest := strings.Repeat("1", 64)
	for name, args := range map[string][]any{
		"kind":                {"environments", "envp_a", "delete", "env-stored", "{}", digest, "pending", "", nil, ""},
		"no target":           {"environments", "envp_a", "issue_key", nil, "{}", digest, "pending", "", nil, ""},
		"target of a create":  {"environments", "envp_a", "create_environment", "env-stored", "{}", digest, "pending", "", nil, ""},
		"missing target":      {"environments", "envp_a", "issue_key", "env-missing", "{}", digest, "pending", "", nil, ""},
		"list payload":        {"environments", "envp_a", "issue_key", "env-stored", "[]", digest, "pending", "", nil, ""},
		"digest":              {"environments", "envp_a", "issue_key", "env-stored", "{}", "abc", "pending", "", nil, ""},
		"undecided approval":  {"environments", "envp_a", "issue_key", "env-stored", "{}", digest, "approved", "", nil, ""},
		"decision on pending": {"environments", "envp_a", "issue_key", "env-stored", "{}", digest, "pending", "user:a", time.Now(), ""},
		"result on rejection": {"environments", "envp_a", "issue_key", "env-stored", "{}", digest, "rejected", "user:a", time.Now(), "envkey_a"},
		"workspace":           {"missing", "envp_a", "create_environment", nil, "{}", digest, "pending", "", nil, ""},
	} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO environment_proposals (workspace_id, id, kind, environment_id, payload, request_digest, proposed_by, created_at, state, decided_by, decided_at, result_key_id) VALUES ($1, $2, $3, $4, $5::text::jsonb, $6, 'user:a', now(), $7, $8, $9, $10)`, args...); err == nil {
			t.Errorf("%s: the table took the row", name)
		}
	}
	proposed, _, err := st.CreateEnvironmentProposal(ctx, store.EnvironmentProposalInput{RequestID: "issue", Kind: store.EnvironmentProposalIssueKey, EnvironmentID: "env-stored", Payload: store.EnvironmentProposalPayload{Label: "watcher"}})
	if err != nil {
		t.Fatal(err)
	}
	// The key's own event passes and the decision's event fails, so the failure
	// comes after every write of the effect.
	if _, err := st.pool.Exec(ctx, `ALTER TABLE events ADD CONSTRAINT proposal_events_refused CHECK (kind NOT IN ('environment.proposed', 'environment.proposal_approved')) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateEnvironmentProposal(ctx, store.EnvironmentProposalInput{RequestID: "other", Kind: store.EnvironmentProposalIssueKey, EnvironmentID: "env-stored", Payload: store.EnvironmentProposalPayload{Label: "other"}}); err == nil {
		t.Fatal("a proposal without its event succeeded")
	}
	if outcome, err := st.DecideEnvironmentProposal(ctx, store.EnvironmentProposalDecision{ProposalID: proposed.ID, Digest: proposed.Digest, State: store.EnvironmentProposalApproved}); err == nil || outcome.Key != nil {
		t.Fatal("a decision without its event succeeded")
	}
	stored, err := st.ListEnvironmentRecords(ctx, store.EnvironmentListQuery{})
	if err != nil || len(stored) != 1 || len(stored[0].Keys) != 0 {
		t.Fatalf("after failed events: %+v, %v", stored, err)
	}
	if page, err := st.ListEnvironmentProposals(ctx, store.EnvironmentProposalQuery{}); err != nil || page.Total != 1 || page.Items[0].State != store.EnvironmentProposalPending {
		t.Fatalf("after failed events: %+v, %v", page, err)
	}
}
