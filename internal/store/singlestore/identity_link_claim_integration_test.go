package singlestore

// Native checks of the claim that names an address's live sign-in link. A
// revocation, a replacement, or a redemption can commit before a link row on
// another partition shows it, so each case puts the row back to its unused
// state with SQL and proves that the claim alone still refuses the link.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

const linkClaimWorkspace = "identity-fixture"

type linkClaimCase struct {
	s     *Store
	ctx   context.Context
	email string
	link  core.IssuedSignInLink
	row   storetest.RevocationRow
}

// newLinkClaimCase issues one link for a pending invitation and proves that
// the claim names it, also after a revocation that finds no invitation.
func newLinkClaimCase(t *testing.T) linkClaimCase {
	t.Helper()
	s, ctx, _ := ownedIdentityFixture(t)
	c := linkClaimCase{s: s, ctx: ctx, email: "claimed@example.test"}
	c.link, c.row = c.issue(t, c.email, store.SignInLinkInvitation)
	before := c.state(t, c.email)
	if err := s.RevokeWorkspaceInvitation(ctx, c.email, linkClaimWorkspace+"-absent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revocation of an absent invitation error=%v, want not found", err)
	}
	requireSameLinkClaimState(t, "the missing revocation", before, c.state(t, c.email))
	return c
}

func (c linkClaimCase) issue(t *testing.T, email string, purpose store.SignInLinkPurpose) (core.IssuedSignInLink, storetest.RevocationRow) {
	t.Helper()
	if purpose == store.SignInLinkInvitation {
		if _, err := c.s.GrantWorkspaceRole(c.ctx, email, linkClaimWorkspace, core.WorkspaceRoleViewer); err != nil {
			t.Fatal(err)
		}
	}
	link, err := c.s.IssueInvitationSignInLink(c.ctx, linkClaimWorkspace, email, purpose)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(link.Value))
	var id string
	if err := c.s.db.QueryRowContext(c.ctx, "SELECT id FROM invitation_signin_tokens WHERE token_hash=?", hash[:]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	row := c.stored(t, email, id)
	if !row.RedeemedAt.IsZero() || !row.ExpiresAt.After(time.Now()) {
		t.Fatalf("issued link %s is used=%v or has expired", id, !row.RedeemedAt.IsZero())
	}
	c.requireHolder(t, email, id)
	return link, row
}

func (c linkClaimCase) stored(t *testing.T, email, id string) storetest.RevocationRow {
	t.Helper()
	for _, row := range revocationRows(t, c.ctx, c.s, email) {
		if row.Table == storetest.RevocationLinks && row.ID == id {
			return row
		}
	}
	t.Fatalf("link %s is not stored", id)
	return storetest.RevocationRow{}
}

// holder reads the address's claim row; ok is false when no row exists.
func (c linkClaimCase) holder(t *testing.T, email string) (holder string, ok bool) {
	t.Helper()
	err := c.s.db.QueryRowContext(c.ctx, "SELECT holder FROM conveyor_locks WHERE `key`=?", lockRowKey(signInLinkClaimKey(email))).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return holder, true
}

func (c linkClaimCase) requireHolder(t *testing.T, email, want string) {
	t.Helper()
	if got, ok := c.holder(t, email); !ok || got != want {
		t.Fatalf("claim of %s stored=%v names %q, want %q", email, ok, got, want)
	}
}

// linkClaimState is the claim, every row of the address, and both ledgers.
type linkClaimState struct {
	holder                string
	claimed               bool
	rows                  []storetest.RevocationRow
	deployment, workspace []core.Event
}

func (c linkClaimCase) state(t *testing.T, email string) linkClaimState {
	t.Helper()
	state := linkClaimState{rows: revocationRows(t, c.ctx, c.s, email), deployment: deploymentEvents(t, c.ctx, c.s, "")}
	state.holder, state.claimed = c.holder(t, email)
	rows, err := c.s.db.QueryContext(c.ctx, "SELECT id,kind,actor_id,actor_role,payload_json,at FROM events_columnstore WHERE workspace_id=? AND task_id IS NULL ORDER BY at,id", linkClaimWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var event core.Event
		var role string
		var payload []byte
		if err := rows.Scan(&event.ID, &event.Kind, &event.ActorID, &role, &payload, &event.At); err != nil {
			t.Fatal(err)
		}
		event.ActorRole, event.Payload = core.ActorRole(role), payload
		state.workspace = append(state.workspace, event)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return state
}

func (s linkClaimState) of(table string) []storetest.RevocationRow {
	var out []storetest.RevocationRow
	for _, row := range s.rows {
		if row.Table == table {
			out = append(out, row)
		}
	}
	return out
}

// requireSameLinkClaimState prints counts and the claim, never a stored row,
// because a row holds digests.
func requireSameLinkClaimState(t *testing.T, what string, before, after linkClaimState) {
	t.Helper()
	if before.holder != after.holder || before.claimed != after.claimed {
		t.Fatalf("%s moved the claim from %q (stored=%v) to %q (stored=%v)", what, before.holder, before.claimed, after.holder, after.claimed)
	}
	if !slices.Equal(before.rows, after.rows) {
		t.Fatalf("%s changed the stored rows of the address: %d before, %d after", what, len(before.rows), len(after.rows))
	}
	if !reflect.DeepEqual(before.deployment, after.deployment) || !reflect.DeepEqual(before.workspace, after.workspace) {
		t.Fatalf("%s changed a ledger: deployment events %d->%d, workspace events %d->%d", what, len(before.deployment), len(after.deployment), len(before.workspace), len(after.workspace))
	}
}

// refuseStale puts the first link's row back to unused, as a reader sees it
// when the row's last write is not visible yet, and proves that redemption
// still refuses and writes nothing.
func (c linkClaimCase) refuseStale(t *testing.T) {
	t.Helper()
	if used := c.stored(t, c.email, c.row.ID); used.RedeemedAt.IsZero() {
		t.Fatalf("link %s was never marked used", c.row.ID)
	}
	result, err := c.s.db.ExecContext(c.ctx, "UPDATE invitation_signin_tokens SET redeemed_at=NULL WHERE id=?", c.row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("reset link %s rows=%d err=%v", c.row.ID, n, err)
	}
	hash := sha256.Sum256([]byte(c.link.Value))
	var redeemable int
	if err := c.s.db.QueryRowContext(c.ctx, "SELECT COUNT(*) FROM invitation_signin_tokens WHERE id=? AND token_hash=? AND redeemed_at IS NULL AND expires_at>CURRENT_TIMESTAMP(6)", c.row.ID, hash[:]).Scan(&redeemable); err != nil || redeemable != 1 {
		t.Fatalf("reset link %s is redeemable by its row=%d err=%v, want 1", c.row.ID, redeemable, err)
	}
	before := c.state(t, c.email)
	session, user, err := c.s.RedeemSignInLink(c.ctx, c.link.Value)
	if !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("stale link %s opens a session or fails otherwise: error=%v, want the invalid credential error", c.row.ID, err)
	}
	if session != (core.DashboardSession{}) || user != (core.IdentityUser{}) {
		t.Fatalf("refused stale link returned session %q for account %q", session.ID, user.ID)
	}
	requireSameLinkClaimState(t, "the refused stale link", before, c.state(t, c.email))
}

// redeem proves that a link works through the same reads and leaves the claim
// at none. It returns the opened session.
func (c linkClaimCase) redeem(t *testing.T, email string, link core.IssuedSignInLink, id string) core.DashboardSession {
	t.Helper()
	before := c.state(t, email)
	session, user, err := c.s.RedeemSignInLink(c.ctx, link.Value)
	if err != nil {
		t.Fatalf("redeem link %s: %v", id, err)
	}
	after := c.state(t, email)
	users, sessions, bindings := after.of(storetest.RevocationUsers), after.of(storetest.RevocationSessions), after.of(storetest.RevocationBindings)
	if len(users) != 1 || users[0].ID != user.ID || len(sessions) != 1 || sessions[0].ID != session.ID || sessions[0].UserID != user.ID ||
		len(bindings) != 1 || bindings[0].ID != linkClaimWorkspace || bindings[0].Value != string(core.WorkspaceRoleViewer) || len(after.of(storetest.RevocationInvitations)) != 0 {
		t.Fatalf("redeemed link %s left %d accounts, %d sessions, %d bindings and %d invitations", id, len(users), len(sessions), len(bindings), len(after.of(storetest.RevocationInvitations)))
	}
	if auth, err := c.s.VerifyDashboardSession(c.ctx, session.Value); err != nil || auth.OwnerUserID != user.ID {
		t.Fatalf("session of link %s owner=%q err=%v", id, auth.OwnerUserID, err)
	}
	if c.stored(t, email, id).RedeemedAt.IsZero() {
		t.Fatalf("redeemed link %s is still unused", id)
	}
	kinds := func(events []core.Event, earlier int) []string {
		var out []string
		for _, event := range events[earlier:] {
			out = append(out, event.Kind)
		}
		slices.Sort(out)
		return out
	}
	if got := kinds(after.deployment, len(before.deployment)); !slices.Equal(got, []string{"identity.dashboard_session_created", "identity.signin_link_redeemed"}) {
		t.Fatalf("redeemed link %s recorded deployment events %v", id, got)
	}
	if got := kinds(after.workspace, len(before.workspace)); !slices.Equal(got, []string{"workspace.membership_granted"}) {
		t.Fatalf("redeemed link %s recorded workspace events %v", id, got)
	}
	c.requireHolder(t, email, signInLinkClaimNone)
	return session
}

// revokeAfter proves that a revocation that comes after the redemption finds no
// invitation, changes nothing, and leaves the session open.
func (c linkClaimCase) revokeAfter(t *testing.T, session core.DashboardSession) {
	t.Helper()
	before := c.state(t, c.email)
	if err := c.s.RevokeWorkspaceInvitation(c.ctx, c.email, linkClaimWorkspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revocation after the redemption error=%v, want not found for the consumed invitation", err)
	}
	requireSameLinkClaimState(t, "the revocation after the redemption", before, c.state(t, c.email))
	if auth, err := c.s.VerifyDashboardSession(c.ctx, session.Value); err != nil || auth.OwnerUserID != session.UserID || session.UserID == "" {
		t.Fatalf("session after the late revocation owner=%q want %q err=%v", auth.OwnerUserID, session.UserID, err)
	}
}

func (c linkClaimCase) redeemFresh(t *testing.T) {
	t.Helper()
	const email = "claimed-control@example.test"
	link, row := c.issue(t, email, store.SignInLinkInvitation)
	c.redeem(t, email, link, row.ID)
}

func TestSingleStoreSignInLinkClaimIntegration(t *testing.T) {
	t.Run("Revoke", func(t *testing.T) {
		c := newLinkClaimCase(t)
		if err := c.s.RevokeWorkspaceInvitation(c.ctx, "unclaimed@example.test", linkClaimWorkspace); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("revocation for an unknown address error=%v, want not found", err)
		}
		if holder, ok := c.holder(t, "unclaimed@example.test"); ok {
			t.Fatalf("a missing revocation created a claim that names %q", holder)
		}

		if err := c.s.RevokeWorkspaceInvitation(c.ctx, c.email, linkClaimWorkspace); err != nil {
			t.Fatal(err)
		}
		c.requireHolder(t, c.email, signInLinkClaimNone)
		c.refuseStale(t)
		c.redeemFresh(t)
	})

	t.Run("Replace", func(t *testing.T) {
		c := newLinkClaimCase(t)
		link, row := c.issue(t, c.email, store.SignInLinkResend)
		if row.ID == c.row.ID || link.Value == c.link.Value {
			t.Fatalf("resend returned link %s again", c.row.ID)
		}
		c.refuseStale(t)
		c.requireHolder(t, c.email, row.ID)
		c.redeem(t, c.email, link, row.ID)
	})

	t.Run("Redeem", func(t *testing.T) {
		c := newLinkClaimCase(t)
		session := c.redeem(t, c.email, c.link, c.row.ID)
		c.revokeAfter(t, session)
		c.refuseStale(t)
		c.redeemFresh(t)
	})

	t.Run("Legacy", func(t *testing.T) {
		c := newLinkClaimCase(t)
		result, err := c.s.db.ExecContext(c.ctx, "UPDATE conveyor_locks SET holder='' WHERE `key`=?", lockRowKey(signInLinkClaimKey(c.email)))
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("clear the claim rows=%d err=%v", n, err)
		}
		c.requireHolder(t, c.email, "")
		c.redeem(t, c.email, c.link, c.row.ID)
	})
}
