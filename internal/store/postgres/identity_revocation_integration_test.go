package postgres

// Native checks of the revocation transaction on PostgreSQL: the order of its
// writes, its rollback, and who wins when a redemption meets it. Shared
// behavior lives in storetest/identity.go.

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// pgRevocationCase is a fresh database schema with one workspace, one pending
// invitation, and its live link.
type pgRevocationCase struct {
	st               *Store
	ctx              context.Context
	workspace, email string
	link             core.IssuedSignInLink
}

func newPGRevocationCase(t *testing.T) pgRevocationCase {
	t.Helper()
	// The cases add fault triggers, which a reset of rows would leave behind.
	st := newInstalledIdentityStore(t, 0)
	id := core.NewTaskID()
	c := pgRevocationCase{st: st, workspace: "revocation-" + id, email: "revocation-" + id + "@example.test"}
	c.ctx, _ = resendIntegrationOwner(t, st, c.workspace)
	c.link = c.invite(t, c.email)
	return c
}

func (c pgRevocationCase) invite(t *testing.T, email string) core.IssuedSignInLink {
	t.Helper()
	if _, err := c.st.GrantWorkspaceRole(c.ctx, email, c.workspace, core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	link, err := c.st.IssueInvitationSignInLink(c.ctx, c.workspace, email, store.SignInLinkInvitation)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

// state is every row of the invited address and both ledgers. A failure
// message names tables and keys only, because the rows hold digests.
type pgRevocationState struct {
	rows                  []storetest.RevocationRow
	deployment, workspace []core.Event
}

func (c pgRevocationCase) state(t *testing.T) pgRevocationState {
	t.Helper()
	state := pgRevocationState{rows: revocationRows(t, c.ctx, c.st, c.email), deployment: deploymentEvents(t, c.ctx, c.st, "")}
	rows, err := c.st.pool.Query(c.ctx, `SELECT id,kind,actor_id,actor_role,payload_json,at FROM events WHERE workspace_id=$1 AND task_id IS NULL ORDER BY at,id`, c.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var event core.Event
		var role string
		if err := rows.Scan(&event.ID, &event.Kind, &event.ActorID, &role, &event.Payload, &event.At); err != nil {
			t.Fatal(err)
		}
		event.ActorRole = core.ActorRole(role)
		state.workspace = append(state.workspace, event)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return state
}

func (s pgRevocationState) keys(table string) []string {
	var keys []string
	for _, row := range s.rows {
		if row.Table == table {
			keys = append(keys, row.ID)
		}
	}
	return keys
}

func (s pgRevocationState) liveLinks() int {
	live := 0
	for _, row := range s.rows {
		if row.Table == storetest.RevocationLinks && row.RedeemedAt.IsZero() {
			live++
		}
	}
	return live
}

func countKind(events []core.Event, kind string) int {
	count := 0
	for _, event := range events {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

func requireSamePGState(t *testing.T, what string, before, after pgRevocationState) {
	t.Helper()
	if !slices.Equal(before.rows, after.rows) {
		t.Fatalf("%s changed the stored rows of the address: %d rows before, %d after, unused links %d and %d", what, len(before.rows), len(after.rows), before.liveLinks(), after.liveLinks())
	}
	if !reflect.DeepEqual(before.deployment, after.deployment) || !reflect.DeepEqual(before.workspace, after.workspace) {
		t.Fatalf("%s changed a ledger: deployment events %d->%d, workspace events %d->%d", what, len(before.deployment), len(after.deployment), len(before.workspace), len(after.workspace))
	}
}

func TestInvitationRevocationTransactionIntegration(t *testing.T) {
	t.Run("Order", func(t *testing.T) {
		c := newPGRevocationCase(t)
		exec := func(sql string) {
			t.Helper()
			if _, err := c.st.pool.Exec(c.ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		// The store hides database messages, and a rollback keeps a sequence's
		// value. So the triggers count in sequences what they saw, also in the
		// attempt that rolls back.
		exec(`CREATE SEQUENCE link_updates; CREATE SEQUENCE revocation_events; CREATE SEQUENCE injected_failures;
CREATE SEQUENCE invitation_at_link_update; CREATE SEQUENCE live_link_at_event;
CREATE FUNCTION check_link_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	PERFORM nextval('link_updates');
	IF EXISTS (SELECT 1 FROM workspace_membership_invitations WHERE email=NEW.email) THEN
		PERFORM nextval('invitation_at_link_update');
		RAISE EXCEPTION 'the link ended while the invitation was still stored';
	END IF;
	RETURN NEW;
END $$;
CREATE TRIGGER check_link_update AFTER UPDATE ON invitation_signin_tokens FOR EACH ROW EXECUTE FUNCTION check_link_update();
CREATE FUNCTION check_revocation_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	PERFORM nextval('revocation_events');
	IF EXISTS (SELECT 1 FROM invitation_signin_tokens WHERE email=NEW.payload_json->>'email' AND redeemed_at IS NULL) THEN
		PERFORM nextval('live_link_at_event');
		RAISE EXCEPTION 'the event was recorded while a link was still live';
	END IF;
	RETURN NEW;
END $$;
CREATE TRIGGER check_revocation_event BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.kind='workspace.membership_revoked') EXECUTE FUNCTION check_revocation_event();
CREATE FUNCTION fail_revocation_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	PERFORM nextval('injected_failures');
	RAISE EXCEPTION 'injected revocation audit failure';
END $$;
CREATE TRIGGER fail_revocation_event AFTER INSERT ON events FOR EACH ROW WHEN (NEW.kind='workspace.membership_revoked') EXECUTE FUNCTION fail_revocation_event()`)
		type sightings struct{ linkUpdates, events, injected, earlyLinkUpdates, liveLinks int64 }
		seen := func() sightings {
			t.Helper()
			var s sightings
			for name, count := range map[string]*int64{"link_updates": &s.linkUpdates, "revocation_events": &s.events, "injected_failures": &s.injected, "invitation_at_link_update": &s.earlyLinkUpdates, "live_link_at_event": &s.liveLinks} {
				if err := c.st.pool.QueryRow(c.ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM `+name).Scan(count); err != nil {
					t.Fatal(err)
				}
			}
			return s
		}

		before := c.state(t)
		if before.liveLinks() != 1 || len(before.keys(storetest.RevocationInvitations)) != 1 {
			t.Fatalf("fixture holds %d unused links and %d invitations, want one of each", before.liveLinks(), len(before.keys(storetest.RevocationInvitations)))
		}
		if err := c.st.RevokeWorkspaceInvitation(c.ctx, c.email, c.workspace); err == nil {
			t.Fatal("revocation succeeded although its audit event failed")
		}
		if got, want := seen(), (sightings{linkUpdates: 1, events: 1, injected: 1}); got != want {
			t.Fatalf("the failed revocation showed the triggers %+v, want %+v: the invitation goes first, then its links end, then the event is recorded", got, want)
		}
		requireSamePGState(t, "the failed revocation", before, c.state(t))

		exec(`DROP TRIGGER fail_revocation_event ON events`)
		if err := c.st.RevokeWorkspaceInvitation(c.ctx, c.email, c.workspace); err != nil {
			t.Fatalf("revocation after the audit recovered: %v", err)
		}
		if got, want := seen(), (sightings{linkUpdates: 2, events: 2, injected: 1}); got != want {
			t.Fatalf("both revocations showed the triggers %+v, want %+v", got, want)
		}
		after := c.state(t)
		if after.liveLinks() != 0 || len(after.keys(storetest.RevocationInvitations)) != 0 || len(after.workspace) != len(before.workspace)+1 || countKind(after.workspace, "workspace.membership_revoked") != 1 {
			t.Fatalf("after the retry unused links=%d invitations=%d revocation events=%d", after.liveLinks(), len(after.keys(storetest.RevocationInvitations)), countKind(after.workspace, "workspace.membership_revoked"))
		}
		if session, user, err := c.st.RedeemSignInLink(c.ctx, c.link.Value); !errors.Is(err, core.ErrInvalidCredential) || session.ID != "" || user.ID != "" {
			t.Fatalf("redemption after the retry session=%q account=%q error=%v", session.ID, user.ID, err)
		}
		requireSamePGState(t, "the refused redemption", after, c.state(t))
	})

	type redemption struct {
		session core.DashboardSession
		user    core.IdentityUser
		err     error
	}
	// hold returns a context that stops at stage until release is called, and a
	// channel that closes when the stage is reached. The test's end releases it
	// too, so a failure never leaves the holder waiting.
	hold := func(t *testing.T, ctx context.Context, stage string) (context.Context, <-chan struct{}, func()) {
		t.Helper()
		reached, released := make(chan struct{}), make(chan struct{})
		release := func() {
			select {
			case <-released:
			default:
				close(released)
			}
		}
		t.Cleanup(release)
		return store.WithIdentityTestHook(ctx, func(at string) error {
			if at == stage {
				close(reached)
				<-released
			}
			return nil
		}), reached, release
	}
	arrive := func(t *testing.T, ctx context.Context, reached, done <-chan struct{}) {
		t.Helper()
		select {
		case <-reached:
		case <-done:
			t.Fatal("the first act finished without reaching its held step")
		case <-ctx.Done():
			t.Fatalf("the first act never reached its held step: %v", ctx.Err())
		}
	}
	// awaitEmailLockWait returns once PostgreSQL reports a session that waits for
	// the address's advisory lock behind the session that holds it.
	awaitEmailLockWait := func(t *testing.T, c pgRevocationCase, ctx context.Context, done <-chan struct{}) {
		t.Helper()
		for {
			select {
			case <-done:
				t.Fatal("the second act finished without waiting for the address lock")
			case <-ctx.Done():
				t.Fatalf("the second act never waited for the address lock: %v", ctx.Err())
			default:
			}
			var waiting int
			if err := c.st.pool.QueryRow(ctx, `WITH address AS (SELECT hashtext('conveyor:identity-email:' || $1)::bigint AS key),
locks AS (SELECT l.pid, l.granted FROM pg_locks l, address WHERE l.locktype='advisory' AND l.objsubid=1
	AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
	AND l.classid::bigint=((address.key >> 32) & 4294967295) AND l.objid::bigint=(address.key & 4294967295))
SELECT count(*) FROM locks waiter JOIN locks holder ON holder.granted AND holder.pid=ANY(pg_blocking_pids(waiter.pid)) WHERE NOT waiter.granted`, c.email).Scan(&waiting); err != nil {
				t.Fatalf("read the address lock: %v", err)
			}
			if waiting == 1 {
				return
			}
		}
	}

	t.Run("Winners/revocation", func(t *testing.T) {
		c := newPGRevocationCase(t)
		ctx, cancel := context.WithTimeout(c.ctx, time.Minute)
		defer cancel()
		held, reached, release := hold(t, ctx, store.IdentityHookInvitationRevokeLocked)
		var revokeErr error
		revoked := make(chan struct{})
		go func() {
			defer close(revoked)
			revokeErr = c.st.RevokeWorkspaceInvitation(held, c.email, c.workspace)
		}()
		defer func() { release(); <-revoked }()
		arrive(t, ctx, reached, revoked)

		var late redemption
		redeemed := make(chan struct{})
		go func() {
			defer close(redeemed)
			late.session, late.user, late.err = c.st.RedeemSignInLink(ctx, c.link.Value)
		}()
		defer func() { release(); <-redeemed }()
		awaitEmailLockWait(t, c, ctx, redeemed)
		release()
		<-revoked
		<-redeemed
		if revokeErr != nil {
			t.Fatalf("revocation that holds the lock: %v", revokeErr)
		}
		if !errors.Is(late.err, core.ErrInvalidCredential) || late.session.ID != "" || late.user.ID != "" {
			t.Fatalf("redemption that waited session=%q account=%q error=%v, want a refusal", late.session.ID, late.user.ID, late.err)
		}
		state := c.state(t)
		if len(state.keys(storetest.RevocationUsers))+len(state.keys(storetest.RevocationSessions))+len(state.keys(storetest.RevocationBindings))+len(state.keys(storetest.RevocationInvitations)) != 0 ||
			state.liveLinks() != 0 || countKind(state.workspace, "workspace.membership_revoked") != 1 || countKind(state.deployment, "identity.signin_link_redeemed") != 0 {
			t.Fatalf("after the revocation won: %d rows, %d unused links, %d revocations, %d redemptions", len(state.rows), state.liveLinks(),
				countKind(state.workspace, "workspace.membership_revoked"), countKind(state.deployment, "identity.signin_link_redeemed"))
		}
	})

	t.Run("Winners/redemption", func(t *testing.T) {
		c := newPGRevocationCase(t)
		ctx, cancel := context.WithTimeout(c.ctx, time.Minute)
		defer cancel()
		held, reached, release := hold(t, ctx, store.IdentityHookSignInRedeemLocked)
		var won redemption
		redeemed := make(chan struct{})
		go func() {
			defer close(redeemed)
			won.session, won.user, won.err = c.st.RedeemSignInLink(held, c.link.Value)
		}()
		defer func() { release(); <-redeemed }()
		arrive(t, ctx, reached, redeemed)

		var revokeErr error
		revoked := make(chan struct{})
		go func() {
			defer close(revoked)
			revokeErr = c.st.RevokeWorkspaceInvitation(ctx, c.email, c.workspace)
		}()
		defer func() { release(); <-revoked }()
		awaitEmailLockWait(t, c, ctx, revoked)
		release()
		<-redeemed
		<-revoked
		if won.err != nil {
			t.Fatalf("redemption that holds the lock: %v", won.err)
		}
		if !errors.Is(revokeErr, store.ErrNotFound) {
			t.Fatalf("revocation that waited error=%v, want not found for the consumed invitation", revokeErr)
		}
		if auth, err := c.st.VerifyDashboardSession(c.ctx, won.session.Value); err != nil || auth.OwnerUserID != won.user.ID {
			t.Fatalf("session of the winning redemption owner=%q error=%v", auth.OwnerUserID, err)
		}
		state := c.state(t)
		if !slices.Equal(state.keys(storetest.RevocationUsers), []string{won.user.ID}) || !slices.Equal(state.keys(storetest.RevocationSessions), []string{won.session.ID}) ||
			!slices.Equal(state.keys(storetest.RevocationBindings), []string{c.workspace}) || len(state.keys(storetest.RevocationInvitations)) != 0 ||
			countKind(state.workspace, "workspace.membership_revoked") != 0 || countKind(state.deployment, "identity.signin_link_redeemed") != 1 {
			t.Fatalf("after the redemption won: %d rows, %d revocations, %d redemptions", len(state.rows),
				countKind(state.workspace, "workspace.membership_revoked"), countKind(state.deployment, "identity.signin_link_redeemed"))
		}
	})
}
