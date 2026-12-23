package singlestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func ownedIdentityFixture(t *testing.T) (*Store, context.Context, core.IdentityUser) {
	t.Helper()
	s := integrationStore(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "identity-fixture")
	cfg := &config.Config{Workspace: "identity-fixture", Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/repo", Base: "main"}}}
	// Identity first: the first workspace of the reset registry binds the
	// deployment owner; bootstrap never heals a later binding (DEC-75(4)).
	if _, err := s.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Fixture", Email: "owner@example.test", DisplayName: "Owner"}, "fixture-bootstrap"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	owner, err := s.VerifyPersonalAccessToken(ctx, "fixture-bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	ctx = store.WithCredential(ctx, core.AuthenticatedCredential{ID: "fixture", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	ctx = userActorContext(ctx, owner.ID)
	return s, ctx, owner
}
func TestIdentitySecurityIntegration(t *testing.T) {
	s, ctx, owner := ownedIdentityFixture(t)
	// Parallel provisioning and bootstrap must still produce one account and organization.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.ProvisionIdentityUser(ctx, " SAME@example.test ", "Same"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE email='same@example.test'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("global email count=%d error=%v", count, err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM orgs").Scan(&count); err != nil || count != 1 {
		t.Fatal("organization singleton missing")
	}
	err := s.identityTx(ctx, func(tx *sql.Tx) error {
		_, err := writeRow(ctx, tx, rowWrite{table: "user_tokens", operation: "INSERT", values: map[string]any{"id": "duplicate", "user_id": owner.ID, "token_hash": []byte("fixture"), "kind": "user", "scope": "operator", "deployment_credential": true}})
		return err
	})
	if err == nil {
		t.Fatal("second deployment credential accepted")
	}
	issued, err := s.IssueOwnPersonalAccessToken(ctx, owner.ID, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var hash []byte
	var kind, scope string
	if err = s.db.QueryRowContext(ctx, "SELECT token_hash,kind,scope FROM user_tokens WHERE id=?", issued.ID).Scan(&hash, &kind, &scope); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte(issued.Value))
	if !bytes.Equal(hash, want[:]) || kind != "user" || scope != "operator" {
		t.Fatal("credential metadata or hash differs")
	}
	// The audit write fails after the profile mutation and must roll it back.
	link, err := s.IssueSignInLink(ctx, owner.Email)
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := s.RedeemSignInLink(ctx, link.Value)
	if err != nil {
		t.Fatal(err)
	}
	badCtx := store.WithActor(ctx, store.Actor{ID: string([]byte{0xff}), Role: core.ActorUser})
	if _, err = s.SetOwnDisplayName(badCtx, owner.ID, session.ID, "must roll back"); err == nil {
		t.Fatal("invalid audit actor accepted")
	}
	current, err := s.GetCallerIdentity(ctx, owner.ID, "")
	if err != nil || current.DisplayName != "Owner" {
		t.Fatal("failed audit committed profile")
	}
	// Both session identifiers and active owner status participate in every use.
	if _, err = s.SetOwnDisplayName(ctx, "foreign", session.ID, "foreign"); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatal("cross-owner session accepted")
	}
	// Sliding needs a stale last use as well as a near expiry: a session used
	// within the refresh interval is verified without a write.
	if _, err = s.db.ExecContext(ctx, "UPDATE dashboard_sessions SET last_used_at=?,expires_at=? WHERE id=?", time.Now().UTC().Add(-10*time.Minute), time.Now().UTC().Add(time.Hour), session.ID); err != nil {
		t.Fatal(err)
	}
	auth, err := s.VerifyDashboardSession(ctx, session.Value)
	if err != nil || time.Until(auth.SessionExpiresAt) < 6*24*time.Hour {
		t.Fatal("session did not slide seven days")
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE users SET status='deactivated' WHERE id=?", owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.VerifyCredential(ctx, issued.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatal("inactive token authenticates")
	}
	if _, err = s.VerifyDashboardSession(ctx, session.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatal("inactive session authenticates")
	}
}
func TestSessionAndMembershipConcurrencyIntegration(t *testing.T) {
	s, ctx, owner := ownedIdentityFixture(t)
	link, err := s.IssueSignInLink(ctx, owner.Email)
	if err != nil {
		t.Fatal(err)
	}
	wins := make(chan bool, 4)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, err := s.RedeemSignInLink(ctx, link.Value); wins <- err == nil }()
	}
	wg.Wait()
	close(wins)
	count := 0
	for win := range wins {
		if win {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("single-use link winners=%d", count)
	}
	member, err := s.ProvisionIdentityUser(ctx, "second@example.test", "Second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.GrantWorkspaceRole(ctx, member.Email, "identity-fixture", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	outcomes := make(chan error, 2)
	for _, uid := range []string{owner.ID, member.ID} {
		wg.Add(1)
		go func() { defer wg.Done(); outcomes <- s.RevokeWorkspaceRole(ctx, uid, "identity-fixture") }()
	}
	wg.Wait()
	close(outcomes)
	success, guard := 0, 0
	for err := range outcomes {
		if err == nil {
			success++
		} else if errors.Is(err, store.ErrLastWorkspaceOperator) {
			guard++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || guard != 1 {
		t.Fatal("concurrent revocation lost last operator")
	}
}

// TestDashboardSessionRefreshIntegration proves on stored rows that a
// verification inside the refresh interval writes nothing and that a stale
// one writes once and stores exactly the expiry it returns. Verification
// never enters identityTx: it records no lock-row acquisition and completes
// while another transaction holds both registry lock rows
// (component-identity-membership).
func TestDashboardSessionRefreshIntegration(t *testing.T) {
	s, ctx, owner := ownedIdentityFixture(t)
	link, err := s.IssueSignInLink(ctx, owner.Email)
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := s.RedeemSignInLink(ctx, link.Value)
	if err != nil {
		t.Fatal(err)
	}
	stored := func() (sql.NullTime, time.Time) {
		t.Helper()
		var lastUsed sql.NullTime
		var expires time.Time
		if err := s.db.QueryRowContext(ctx, "SELECT last_used_at,expires_at FROM dashboard_sessions WHERE id=?", session.ID).Scan(&lastUsed, &expires); err != nil {
			t.Fatal(err)
		}
		return lastUsed, expires
	}
	attempts := 0
	verify := func(t *testing.T) core.AuthenticatedCredential {
		t.Helper()
		hooked := store.WithIdentityTestHook(ctx, func(stage string) error {
			if stage == store.IdentityHookSessionRefreshing {
				attempts++
			}
			return nil
		})
		observedCtx, observed := observeLockReturn(hooked)
		auth, err := s.VerifyDashboardSession(observedCtx, session.Value)
		if err != nil {
			t.Fatal(err)
		}
		if !observed.at.IsZero() {
			t.Fatal("session verification acquired a lock row")
		}
		return auth
	}

	// A never-used session counts from its creation, so it is fresh.
	beforeUsed, beforeExpires := stored()
	if beforeUsed.Valid {
		t.Fatalf("minted session last_used_at=%s, want null", beforeUsed.Time)
	}
	for range 2 {
		if auth := verify(t); !auth.SessionExpiresAt.IsZero() {
			t.Fatalf("unused fresh session refreshed to %s", auth.SessionExpiresAt)
		}
	}
	if afterUsed, afterExpires := stored(); afterUsed.Valid || !afterExpires.Equal(beforeExpires) || attempts != 0 {
		t.Fatalf("unused fresh verification wrote: last_used=%v expires %s->%s attempts=%d", afterUsed, beforeExpires, afterExpires, attempts)
	}

	if _, err = s.db.ExecContext(ctx, "UPDATE dashboard_sessions SET last_used_at=DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL 1 MINUTE) WHERE id=?", session.ID); err != nil {
		t.Fatal(err)
	}
	beforeUsed, beforeExpires = stored()
	for range 2 {
		if auth := verify(t); !auth.SessionExpiresAt.IsZero() {
			t.Fatalf("fresh session refreshed to %s", auth.SessionExpiresAt)
		}
	}
	if afterUsed, afterExpires := stored(); !afterUsed.Time.Equal(beforeUsed.Time) || !afterExpires.Equal(beforeExpires) || attempts != 0 {
		t.Fatalf("fresh verification wrote: last_used %s->%s expires %s->%s attempts=%d", beforeUsed.Time, afterUsed.Time, beforeExpires, afterExpires, attempts)
	}

	if _, err = s.db.ExecContext(ctx, "UPDATE dashboard_sessions SET last_used_at=DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL 10 MINUTE),expires_at=DATE_ADD(CURRENT_TIMESTAMP(6),INTERVAL 1 HOUR) WHERE id=?", session.ID); err != nil {
		t.Fatal(err)
	}
	beforeUsed, _ = stored()
	auth := verify(t)
	afterUsed, afterExpires := stored()
	if attempts != 1 || !afterUsed.Time.After(beforeUsed.Time) || !auth.SessionExpiresAt.Equal(afterExpires) || time.Until(afterExpires) < 6*24*time.Hour+23*time.Hour {
		t.Fatalf("stale verification: last_used %s->%s stored=%s output=%s attempts=%d", beforeUsed.Time, afterUsed.Time, afterExpires, auth.SessionExpiresAt, attempts)
	}

	// Another transaction holds both registry lock rows that identityTx
	// takes; fresh and stale verifications still complete. The deadline is
	// only a failure bound for a verification that would wait on them.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, key := range []string{"workspace-registry", "identity-registry"} {
		if err = lockKey(ctx, tx, key); err != nil {
			t.Fatal(err)
		}
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err = s.VerifyDashboardSession(bounded, session.Value); err != nil {
		t.Fatalf("fresh verification under held registry locks: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE dashboard_sessions SET last_used_at=DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL 10 MINUTE) WHERE id=?", session.ID); err != nil {
		t.Fatal(err)
	}
	if refreshed, err := s.VerifyDashboardSession(bounded, session.Value); err != nil || refreshed.SessionExpiresAt.IsZero() {
		t.Fatalf("stale verification under held registry locks: output=%s err=%v", refreshed.SessionExpiresAt, err)
	}
}

// TestCredentialVerificationLockFreeIntegration proves on stored rows that
// bearer verification inside the stamp interval writes nothing and that a
// stale one stamps last_used_at once. Verification never enters identityTx:
// it records no lock-row acquisition and completes while another
// transaction holds both registry lock rows, and a revocation committed
// there still refuses the next use (component-identity-membership;
// req-security-boundaries AC-2.1).
func TestCredentialVerificationLockFreeIntegration(t *testing.T) {
	s, ctx, owner := ownedIdentityFixture(t)
	issued, err := s.IssueOwnPersonalAccessToken(ctx, owner.ID, "lock-free")
	if err != nil {
		t.Fatal(err)
	}
	stored := func() sql.NullTime {
		t.Helper()
		var lastUsed sql.NullTime
		if err := s.db.QueryRowContext(ctx, "SELECT last_used_at FROM user_tokens WHERE id=?", issued.ID).Scan(&lastUsed); err != nil {
			t.Fatal(err)
		}
		return lastUsed
	}
	stamps := 0
	verify := func(t *testing.T, ctx context.Context) {
		t.Helper()
		hooked := store.WithIdentityTestHook(ctx, func(stage string) error {
			if stage == store.IdentityHookCredentialStamping {
				stamps++
			}
			return nil
		})
		observedCtx, observed := observeLockReturn(hooked)
		auth, err := s.VerifyCredential(observedCtx, issued.Value)
		if err != nil {
			t.Fatal(err)
		}
		if auth.ID != issued.ID || auth.OwnerUserID != owner.ID {
			t.Fatalf("verification=%+v, want credential %q", auth, issued.ID)
		}
		if !observed.at.IsZero() {
			t.Fatal("bearer verification acquired a lock row")
		}
	}

	// A never-used credential is stale: the first verification stamps it.
	if before := stored(); before.Valid {
		t.Fatalf("issued credential last_used_at=%s, want null", before.Time)
	}
	verify(t, ctx)
	first := stored()
	if !first.Valid || stamps != 1 {
		t.Fatalf("unused verification: last_used=%v stamps=%d, want one stamp", first, stamps)
	}
	verify(t, ctx)
	if again := stored(); !again.Time.Equal(first.Time) || stamps != 1 {
		t.Fatalf("fresh verification wrote: last_used %s->%s stamps=%d", first.Time, again.Time, stamps)
	}

	// Another transaction holds both registry lock rows that identityTx
	// takes; fresh and stale verifications still complete. The deadline is
	// only a failure bound for a verification that would wait on them.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, key := range []string{"workspace-registry", "identity-registry"} {
		if err = lockKey(ctx, tx, key); err != nil {
			t.Fatal(err)
		}
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	verify(t, bounded)
	if _, err = s.db.ExecContext(ctx, "UPDATE user_tokens SET last_used_at=DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL 10 MINUTE) WHERE id=?", issued.ID); err != nil {
		t.Fatal(err)
	}
	before := stored()
	verify(t, bounded)
	if after := stored(); stamps != 2 || !after.Time.After(before.Time) {
		t.Fatalf("stale verification under held registry locks: last_used %s->%s stamps=%d", before.Time, after.Time, stamps)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Revocation keeps identityTx and refuses the next use inside the
	// stamp interval.
	if _, err = s.RevokeOwnPersonalAccessToken(ctx, owner.ID, issued.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.VerifyCredential(bounded, issued.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("revoked credential verification err=%v, want invalid credential", err)
	}
}

// adminRuleMarker is the stored deployment marker.
type adminRuleMarker struct {
	id, userID, kind, scope string
	tokenHash               []byte
}

// adminRuleBinding is one stored workspace role binding.
type adminRuleBinding struct {
	workspaceID, userID, role string
	createdAt, updatedAt      time.Time
}

// adminRuleInvitation is one stored workspace invitation.
type adminRuleInvitation struct {
	workspaceID, email, role, invitedBy string
	createdAt                           time.Time
}

// adminRuleQuery scans every row of query and fails the test on any query,
// scan or iteration error.
func adminRuleQuery[T any](t *testing.T, st *Store, scan func(*sql.Rows) (T, error), query string, args ...any) []T {
	t.Helper()
	rows, err := st.db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var items []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return items
}

func adminRuleReadMarker(t *testing.T, st *Store) adminRuleMarker {
	t.Helper()
	markers := adminRuleQuery(t, st, func(rows *sql.Rows) (marker adminRuleMarker, err error) {
		err = rows.Scan(&marker.id, &marker.userID, &marker.kind, &marker.scope, &marker.tokenHash)
		return marker, err
	}, "SELECT id,user_id,kind,scope,token_hash FROM user_tokens WHERE deployment_credential=TRUE")
	if len(markers) != 1 {
		t.Fatalf("deployment markers=%d, want 1", len(markers))
	}
	return markers[0]
}

// adminRuleReadBindings returns every stored workspace role binding.
func adminRuleReadBindings(t *testing.T, st *Store) []adminRuleBinding {
	t.Helper()
	return adminRuleQuery(t, st, func(rows *sql.Rows) (binding adminRuleBinding, err error) {
		err = rows.Scan(&binding.workspaceID, &binding.userID, &binding.role, &binding.createdAt, &binding.updatedAt)
		binding.createdAt, binding.updatedAt = binding.createdAt.UTC(), binding.updatedAt.UTC()
		return binding, err
	}, "SELECT workspace_id,user_id,role,created_at,updated_at FROM workspace_role_bindings ORDER BY workspace_id,user_id")
}

func adminRuleReadInvitations(t *testing.T, st *Store, email string) []adminRuleInvitation {
	t.Helper()
	return adminRuleQuery(t, st, func(rows *sql.Rows) (invitation adminRuleInvitation, err error) {
		err = rows.Scan(&invitation.workspaceID, &invitation.email, &invitation.role, &invitation.invitedBy, &invitation.createdAt)
		invitation.createdAt = invitation.createdAt.UTC()
		return invitation, err
	}, "SELECT workspace_id,email,role,invited_by,created_at FROM workspace_membership_invitations WHERE email=? ORDER BY workspace_id", email)
}

// adminRuleRoles maps workspace ID to the role that userID holds there.
func adminRuleRoles(t *testing.T, st *Store, userID string) map[string]string {
	t.Helper()
	roles := map[string]string{}
	for _, binding := range adminRuleReadBindings(t, st) {
		if binding.userID == userID {
			roles[binding.workspaceID] = binding.role
		}
	}
	return roles
}

func adminRuleUserContext(base context.Context, userID string) context.Context {
	ctx := store.WithCredential(base, core.AuthenticatedCredential{ID: "admin-rule", OwnerUserID: userID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	return userActorContext(ctx, userID)
}

// TestAdminRuleMarkerRepairSingleStoreIntegration proves that bootstrap
// repairs a deployment marker with a wrong kind or a wrong scope for the same
// owner and changes no workspace role binding (DEC-275;
// component-identity-membership).
func TestAdminRuleMarkerRepairSingleStoreIntegration(t *testing.T) {
	st := integrationStore(t)
	const token, workspace = "admin-rule-repair-token", "admin-rule-repair"
	hash := sha256.Sum256([]byte(token))
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Repair", Email: "repair-owner@example.test", DisplayName: "Repair Owner"}, token); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := adminRuleUserContext(ctx, owner.ID)
	if _, err := st.CreateWorkspace(store.WithWorkspace(ownerCtx, workspace), workspace, "Admin Rule Repair", &config.Config{Workspace: workspace}); err != nil {
		t.Fatal(err)
	}
	maintainer, err := st.ProvisionIdentityUser(ownerCtx, "repair-maintainer@example.test", "Repair Maintainer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(ownerCtx, maintainer.Email, workspace, core.WorkspaceRoleMaintainer); err != nil {
		t.Fatal(err)
	}
	for userID, want := range map[string]string{owner.ID: "operator", maintainer.ID: "maintainer"} {
		if roles := adminRuleRoles(t, st, userID); len(roles) != 1 || roles[workspace] != want {
			t.Fatalf("seeded roles of %s=%v, want %s in %s", userID, roles, want, workspace)
		}
	}

	for _, row := range []struct{ name, kind, scope string }{
		{"wrong kind", "agent", "operator"},
		{"wrong scope", "user", "user"},
	} {
		t.Run(row.name, func(t *testing.T) {
			healthy := adminRuleReadMarker(t, st)
			if healthy.kind != "user" || healthy.scope != "operator" || healthy.userID != owner.ID {
				t.Fatalf("marker before corruption kind=%s scope=%s owner=%s", healthy.kind, healthy.scope, healthy.userID)
			}
			if _, err := st.db.ExecContext(ctx, "UPDATE user_tokens SET kind=?,scope=? WHERE id=?", row.kind, row.scope, healthy.id); err != nil {
				t.Fatal(err)
			}
			if seeded := adminRuleReadMarker(t, st); seeded.id != healthy.id || seeded.kind != row.kind || seeded.scope != row.scope || seeded.userID != owner.ID || !bytes.Equal(seeded.tokenHash, hash[:]) {
				t.Fatalf("corrupted marker id=%s kind=%s scope=%s owner=%s, want %s, %s, %s and %s with the same hash", seeded.id, seeded.kind, seeded.scope, seeded.userID, healthy.id, row.kind, row.scope, owner.ID)
			}
			before := adminRuleReadBindings(t, st)

			changed, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Other", Email: "repair-other@example.test", DisplayName: "Repair Other"}, token)
			if err != nil || !changed {
				t.Fatalf("repair changed=%t err=%v, want a change", changed, err)
			}
			repaired := adminRuleReadMarker(t, st)
			if repaired.kind != "user" {
				t.Fatalf("marker kind not user: %q", repaired.kind)
			}
			if repaired.scope != "operator" {
				t.Fatalf("marker scope not operator: %q", repaired.scope)
			}
			if repaired.userID != owner.ID {
				t.Fatalf("marker owner changed from %s to %s", owner.ID, repaired.userID)
			}
			after := adminRuleReadBindings(t, st)
			if len(before) < 2 {
				t.Fatalf("binding snapshot holds %d bindings, want at least 2", len(before))
			}
			if !slices.Equal(before, after) {
				t.Fatalf("repair changed binding snapshot: before=%+v after=%+v", before, after)
			}
		})
	}
}

// adminRuleInsertFault fails one account's role insert into workspace b before
// it reaches the database, and records in order each transaction boundary and
// each of the account's role inserts. An insert into another workspace is
// recorded only after the database reports one written row.
type adminRuleInsertFault struct {
	mu     sync.Mutex
	userID string
	err    error // nil disables the fault
	trace  []string
}

func (f *adminRuleInsertFault) record(entry string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trace = append(f.trace, entry)
}

// exec runs one statement, or fails it when it is the faulted insert.
func (f *adminRuleInsertFault) exec(query string, args []driver.NamedValue, run func() (driver.Result, error)) (driver.Result, error) {
	if !strings.HasPrefix(query, "INSERT INTO workspace_role_bindings(") || len(args) != 3 || args[1].Value != f.userID {
		return run()
	}
	workspace, _ := args[0].Value.(string)
	f.mu.Lock()
	fault := f.err
	f.mu.Unlock()
	if workspace == "b" && fault != nil {
		f.record("attempt b")
		return nil, fault
	}
	result, err := run()
	if err != nil {
		// The driver answers ErrSkip to ask for a prepared statement, which
		// comes back through adminRuleStmt.
		return nil, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if rows == 1 {
		f.record("insert " + workspace)
	}
	return result, nil
}

type adminRuleConnector struct {
	driver.Connector
	fault *adminRuleInsertFault
}

func (c adminRuleConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// recordingConn forwards the driver's optional interfaces. Its recorder
	// stays off.
	return &adminRuleConn{recordingConn: &recordingConn{Conn: conn, recorder: &selectedBytesRecorder{}}, fault: c.fault}, nil
}

type adminRuleConn struct {
	*recordingConn
	fault *adminRuleInsertFault
}

func (c *adminRuleConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.recordingConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.fault.record("begin")
	return &adminRuleTx{Tx: tx, fault: c.fault}, nil
}

func (c *adminRuleConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.fault.exec(query, args, func() (driver.Result, error) { return c.recordingConn.ExecContext(ctx, query, args) })
}

func (c *adminRuleConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &adminRuleStmt{recordingStmt: &recordingStmt{Stmt: stmt, recorder: c.recorder, query: query}, fault: c.fault}, nil
}

type adminRuleStmt struct {
	*recordingStmt
	fault *adminRuleInsertFault
}

func (s *adminRuleStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.fault.exec(s.query, args, func() (driver.Result, error) { return s.recordingStmt.ExecContext(ctx, args) })
}

type adminRuleTx struct {
	driver.Tx
	fault *adminRuleInsertFault
}

func (x *adminRuleTx) Commit() error {
	x.fault.record("commit")
	return x.Tx.Commit()
}

func (x *adminRuleTx) Rollback() error {
	x.fault.record("rollback")
	return x.Tx.Rollback()
}

// TestAdminRuleInvitationRollbackSingleStoreIntegration proves that
// provisioning an existing active account consumes all of its pending
// invitations or none (DEC-275; component-identity-membership). A wrapped
// driver fails the second role insert only. Its trace shows that the database
// wrote the first role inside the open transaction before that failure.
func TestAdminRuleInvitationRollbackSingleStoreIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	inviter, err := st.ProvisionIdentityUser(ctx, "admin-rule-inviter@example.test", "Inviter")
	if err != nil {
		t.Fatal(err)
	}
	target, err := st.ProvisionIdentityUser(ctx, "admin-rule-target@example.test", "Target")
	if err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{"a", "b"} {
		if _, err := st.CreateWorkspace(store.WithWorkspace(adminRuleUserContext(ctx, inviter.ID), workspace), workspace, "Admin Rule "+workspace, &config.Config{Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
	}
	// A grant would bind an active account at once, so the pending rows are
	// written directly, and b before a.
	seededAt := time.Date(2026, time.January, 2, 3, 4, 5, 6000, time.UTC)
	want := []adminRuleInvitation{
		{workspaceID: "a", email: target.Email, role: "contributor", invitedBy: inviter.ID, createdAt: seededAt.Add(time.Hour)},
		{workspaceID: "b", email: target.Email, role: "maintainer", invitedBy: inviter.ID, createdAt: seededAt},
	}
	for _, invitation := range []adminRuleInvitation{want[1], want[0]} {
		if _, err := st.db.ExecContext(ctx, "INSERT INTO workspace_membership_invitations(workspace_id,email,role,invited_by,created_at) VALUES(?,?,?,?,?)",
			invitation.workspaceID, invitation.email, invitation.role, invitation.invitedBy, invitation.createdAt); err != nil {
			t.Fatal(err)
		}
	}
	if caller, err := st.GetCallerIdentity(ctx, target.ID, ""); err != nil || caller.ID != target.ID || target.Status != "active" {
		t.Fatalf("target identity=%+v status=%q err=%v, want active %s", caller, target.Status, err, target.ID)
	}
	if roles := adminRuleRoles(t, st, target.ID); len(roles) != 0 {
		t.Fatalf("target starts with roles %v", roles)
	}
	if pending := adminRuleReadInvitations(t, st, target.Email); !slices.Equal(pending, want) {
		t.Fatalf("seeded invitations=%+v, want %+v", pending, want)
	}

	injected := errors.New("injected second role insert failure")
	fault := &adminRuleInsertFault{userID: target.ID, err: injected}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(adminRuleConnector{Connector: connector, fault: fault})
	t.Cleanup(func() { _ = db.Close() })
	faulted := &Store{db: db, log: s2log.New(db)}

	_, err = faulted.ProvisionIdentityUser(ctx, target.Email, "Ignored Name")
	fault.mu.Lock()
	trace := slices.Clone(fault.trace)
	fault.err, fault.trace = nil, nil
	fault.mu.Unlock()
	t.Logf("driver order: %s", strings.Join(trace, ", "))
	if !slices.Contains(trace, "insert a") {
		t.Fatalf("first insert did not complete: trace=%q err=%v", trace, err)
	}
	if !slices.Contains(trace, "attempt b") {
		t.Fatalf("second insert not reached: trace=%q err=%v", trace, err)
	}
	if ordered := []string{"begin", "insert a", "attempt b", "rollback"}; !slices.Equal(trace, ordered) {
		t.Fatalf("driver order=%q, want %q", trace, ordered)
	}
	if !errors.Is(err, injected) {
		t.Fatalf("injected failure not returned: err=%v", err)
	}
	if roles := adminRuleRoles(t, st, target.ID); len(roles) != 0 {
		t.Fatalf("first role survived rollback: roles=%v", roles)
	}
	if pending := adminRuleReadInvitations(t, st, target.Email); !slices.Equal(pending, want) {
		t.Fatalf("pending invitations changed: got %+v, want %+v", pending, want)
	}

	// Without the fault the same call consumes both invitations.
	retried, err := faulted.ProvisionIdentityUser(ctx, target.Email, "Ignored Name")
	if err != nil || retried.ID != target.ID {
		t.Fatalf("retry user=%+v err=%v, want %s", retried, err, target.ID)
	}
	if roles := adminRuleRoles(t, st, target.ID); len(roles) != 2 || roles["a"] != "contributor" || roles["b"] != "maintainer" {
		t.Fatalf("retry roles=%v, want contributor in a and maintainer in b", roles)
	}
	if pending := adminRuleReadInvitations(t, st, target.Email); len(pending) != 0 {
		t.Fatalf("retry left pending invitations %+v", pending)
	}
}
