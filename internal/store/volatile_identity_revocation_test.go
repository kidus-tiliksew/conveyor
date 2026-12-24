package store

// Native checks of what an invitation revocation does to stored sign-in links
// in the volatile backend, and the readers the memory conformance entry point
// supplies for the shared cases in storetest/identity.go.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// DeploymentEventsForTest returns the volatile deployment events whose kind
// starts with kindPrefix, ascending by time and then ID. The taskless bucket
// also holds workspace events, so the reader selects the deployment kinds
// first; the PostgreSQL ledger admits no other kind.
func DeploymentEventsForTest(t *testing.T, st Backend, kindPrefix string) []core.Event {
	t.Helper()
	m := st.(*volatileMemory)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []core.Event
	for _, event := range m.events[""] {
		if !strings.HasPrefix(event.Kind, "identity.") {
			continue
		}
		if strings.HasPrefix(event.Kind, kindPrefix) {
			event.Payload = slices.Clone(event.Payload)
			out = append(out, event)
		}
	}
	slices.SortFunc(out, func(a, b core.Event) int {
		if order := a.At.Compare(b.At); order != 0 {
			return order
		}
		return int(a.ID - b.ID)
	})
	return out
}

// ReactivateUserForTest marks one deactivated account active again.
func ReactivateUserForTest(t *testing.T, st Backend, userID string) {
	t.Helper()
	m := st.(*volatileMemory)
	m.lock()
	defer m.unlock()
	user, ok := m.users[userID]
	if !ok || user.Status != "deactivated" {
		t.Fatalf("account %s exists=%v with status %q, want a deactivated account", userID, ok, user.Status)
	}
	user.Status = "active"
	m.users[userID] = user
}

// RevocationRowForTest is one stored volatile identity row, with the fields of
// storetest.RevocationRow.
type RevocationRowForTest struct {
	Table, ID, UserID, Value string
	ExpiresAt, RedeemedAt    time.Time
	Record                   string
}

// RevocationRowsForTest returns every stored identity row that belongs to
// email, ordered by table and key.
func RevocationRowsForTest(t *testing.T, st Backend, email string) []RevocationRowForTest {
	t.Helper()
	m := st.(*volatileMemory)
	m.mu.RLock()
	defer m.mu.RUnlock()
	record := func(row any) string {
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	owned := map[string]bool{}
	var rows []RevocationRowForTest
	for id, user := range m.users {
		if user.Email == email {
			owned[id] = true
			rows = append(rows, RevocationRowForTest{Table: "users", ID: id, Value: user.Status, Record: record(user)})
		}
	}
	for id, session := range m.sessions {
		if owned[session.UserID] {
			rows = append(rows, RevocationRowForTest{Table: "dashboard_sessions", ID: id, UserID: session.UserID, Record: record(session)})
		}
	}
	for key, binding := range m.memberships {
		if owned[key.id] {
			rows = append(rows, RevocationRowForTest{Table: "workspace_role_bindings", ID: key.workspace, UserID: key.id, Value: string(binding.Role), Record: record(binding)})
		}
	}
	for key, invitation := range m.invitations {
		if key.id == email {
			rows = append(rows, RevocationRowForTest{Table: "workspace_membership_invitations", ID: key.workspace, Value: string(invitation.Role), Record: record(invitation)})
		}
	}
	for id, link := range m.signInLinks {
		if link.Email != email && !owned[link.UserID] {
			continue
		}
		row := RevocationRowForTest{Table: "invitation_signin_tokens", ID: id, UserID: link.UserID, ExpiresAt: link.ExpiresAt, Record: record(link)}
		if link.RedeemedAt != nil {
			row.RedeemedAt = *link.RedeemedAt
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b RevocationRowForTest) int {
		return strings.Compare(a.Table+"\x00"+a.ID+"\x00"+a.UserID, b.Table+"\x00"+b.ID+"\x00"+b.UserID)
	})
	return rows
}

// AccountTokenRowsForTest returns every stored access token of one account,
// ordered by ID.
func AccountTokenRowsForTest(t *testing.T, st Backend, userID string) []string {
	t.Helper()
	m := st.(*volatileMemory)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var rows []string
	for id, credential := range m.credentials {
		if credential.UserID != userID {
			continue
		}
		encoded, err := json.Marshal(credential)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), "token_hash") {
			t.Fatal("a stored token no longer encodes its digest")
		}
		rows = append(rows, id+" "+string(encoded))
	}
	slices.Sort(rows)
	return rows
}

func TestVolatileRevocationLinkRows(t *testing.T) {
	invite := func(t *testing.T, m *volatileMemory, ctx context.Context, email string) (core.IssuedSignInLink, string) {
		t.Helper()
		if _, err := m.GrantWorkspaceRole(ctx, email, "alpha", core.WorkspaceRoleViewer); err != nil {
			t.Fatal(err)
		}
		link, err := m.IssueInvitationSignInLink(ctx, "alpha", email, SignInLinkInvitation)
		if err != nil {
			t.Fatal(err)
		}
		links, _ := m.snapshotResendState()
		for id, stored := range links {
			if stored.Email == email && stored.RedeemedAt == nil {
				return link, id
			}
		}
		t.Fatalf("no unused stored link for %s", email)
		return core.IssuedSignInLink{}, ""
	}

	t.Run("every unused row ends and a used row keeps its time", func(t *testing.T) {
		m, ctx, _ := volatileResendFixture(t)
		email := "volatile-revoked@example.test"
		_, issued := invite(t, m, ctx, email)
		_, other := invite(t, m, ctx, "volatile-other@example.test")
		now := time.Now().UTC()
		used := now.Add(-time.Hour)
		m.mu.Lock()
		m.signInLinks["seed-expired"] = signInLink{ID: "seed-expired", Email: email, TokenHash: []byte("expired"), ExpiresAt: now.Add(-time.Minute)}
		m.signInLinks["seed-live"] = signInLink{ID: "seed-live", Email: email, UserID: "usr_named", TokenHash: []byte("live"), ExpiresAt: now.Add(time.Minute)}
		m.signInLinks["seed-used"] = signInLink{ID: "seed-used", Email: email, TokenHash: []byte("used"), ExpiresAt: now.Add(time.Minute), RedeemedAt: &used}
		m.mu.Unlock()
		before, _ := m.snapshotResendState()

		earliest := time.Now().UTC()
		if err := m.RevokeWorkspaceInvitation(ctx, email, "alpha"); err != nil {
			t.Fatal(err)
		}
		latest := time.Now().UTC()
		after, _ := m.snapshotResendState()
		if len(after) != len(before) {
			t.Fatalf("revocation left %d links of %d", len(after), len(before))
		}
		ended := after[issued].RedeemedAt
		if ended == nil || ended.Before(earliest) || ended.After(latest) {
			t.Fatalf("issued link use time=%v, want the time of the revocation", ended)
		}
		for id, want := range before {
			if id == issued || id == "seed-expired" || id == "seed-live" {
				want.RedeemedAt = ended
			}
			if got := after[id]; !reflect.DeepEqual(got, want) {
				t.Fatalf("link %s after the revocation: used at %v, want %v, and no other change", id, got.RedeemedAt, want.RedeemedAt)
			}
		}
		if after[other].RedeemedAt != nil || !after["seed-used"].RedeemedAt.Equal(used) {
			t.Fatalf("another address ended=%v, earlier use time=%v want %v", after[other].RedeemedAt != nil, after["seed-used"].RedeemedAt, used)
		}
	})

	t.Run("a missing invitation changes nothing", func(t *testing.T) {
		m, ctx, _ := volatileResendFixture(t)
		email := "volatile-missing@example.test"
		link, _ := invite(t, m, ctx, email)
		links, events := m.snapshotResendState()
		if err := m.RevokeWorkspaceInvitation(ctx, email, "beta"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("revocation of an absent invitation error=%v, want not found", err)
		}
		if afterLinks, afterEvents := m.snapshotResendState(); !reflect.DeepEqual(afterLinks, links) || afterEvents != events {
			t.Fatalf("refused revocation changed links or recorded events %d->%d", events, afterEvents)
		}
		if _, _, err := m.RedeemSignInLink(ctx, link.Value); err != nil {
			t.Fatalf("link refused after a refused revocation: %v", err)
		}
	})

	// held returns a context whose hook proves that stage runs under the store
	// lock, and a check that the hook ran and that the lock is free again.
	held := func(t *testing.T, m *volatileMemory, ctx context.Context, stage string) (context.Context, func()) {
		t.Helper()
		free := func(when string) {
			t.Helper()
			if !m.mu.TryLock() {
				t.Fatalf("the store lock is held %s %s", when, stage)
			}
			m.mu.Unlock()
		}
		free("before")
		reached := 0
		hooked := WithIdentityTestHook(ctx, func(at string) error {
			if at != stage {
				return nil
			}
			reached++
			if m.mu.TryLock() {
				m.mu.Unlock()
				t.Errorf("the store lock is free at %s", stage)
			}
			return nil
		})
		return hooked, func() {
			t.Helper()
			if reached != 1 {
				t.Fatalf("hook %s ran %d times, want once", stage, reached)
			}
			free("after")
		}
	}

	t.Run("revocation before redemption", func(t *testing.T) {
		m, ctx, _ := volatileResendFixture(t)
		email := "volatile-revoke-first@example.test"
		link, id := invite(t, m, ctx, email)
		hooked, done := held(t, m, ctx, IdentityHookInvitationRevokeLocked)
		if err := m.RevokeWorkspaceInvitation(hooked, email, "alpha"); err != nil {
			t.Fatal(err)
		}
		done()
		if session, user, err := m.RedeemSignInLink(ctx, link.Value); !errors.Is(err, core.ErrInvalidCredential) || session.ID != "" || user.ID != "" {
			t.Fatalf("redemption after the revocation session=%q account=%q error=%v", session.ID, user.ID, err)
		}
		rows := RevocationRowsForTest(t, m, email)
		if len(rows) != 1 || rows[0].ID != id || rows[0].RedeemedAt.IsZero() {
			t.Fatalf("%d rows are left for the address, want only its ended link", len(rows))
		}
	})

	t.Run("redemption before revocation", func(t *testing.T) {
		m, ctx, _ := volatileResendFixture(t)
		email := "volatile-redeem-first@example.test"
		link, _ := invite(t, m, ctx, email)
		hooked, done := held(t, m, ctx, IdentityHookSignInRedeemLocked)
		session, user, err := m.RedeemSignInLink(hooked, link.Value)
		if err != nil {
			t.Fatal(err)
		}
		done()
		rows := RevocationRowsForTest(t, m, email)
		_, events := m.snapshotResendState()
		if err := m.RevokeWorkspaceInvitation(ctx, email, "alpha"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("revocation after the redemption error=%v, want not found", err)
		}
		if _, after := m.snapshotResendState(); !reflect.DeepEqual(RevocationRowsForTest(t, m, email), rows) || after != events {
			t.Fatalf("late revocation changed rows or recorded events %d->%d", events, after)
		}
		if auth, err := m.VerifyDashboardSession(ctx, session.Value); err != nil || auth.OwnerUserID != user.ID {
			t.Fatalf("session after a late revocation owner=%q error=%v", auth.OwnerUserID, err)
		}
	})

	t.Run("deployment events are ordered by time and then ID", func(t *testing.T) {
		m, ctx, _ := volatileResendFixture(t)
		if _, err := m.GrantWorkspaceRole(ctx, "volatile-ledger@example.test", "alpha", core.WorkspaceRoleViewer); err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Add(time.Hour)
		seed := func(id int64, at time.Time) core.Event {
			return core.Event{ID: id, Kind: "identity.signin_link_issued", ActorID: "system", ActorRole: core.ActorSystem, Payload: core.JSONPayload(struct{}{}), At: at}
		}
		m.mu.Lock()
		m.events[""] = append(m.events[""], seed(1_000_009, at.Add(time.Second)), seed(1_000_010, at), seed(1_000_002, at))
		m.mu.Unlock()
		var order []int64
		for _, event := range DeploymentEventsForTest(t, m, "") {
			if !strings.HasPrefix(event.Kind, "identity.") {
				t.Fatalf("the empty prefix returned %s, which is no deployment event", event.Kind)
			}
			if event.ID > 1_000_000 {
				order = append(order, event.ID)
			}
		}
		if want := []int64{1_000_002, 1_000_010, 1_000_009}; !slices.Equal(order, want) {
			t.Fatalf("deployment event order=%v want %v", order, want)
		}
	})
}
