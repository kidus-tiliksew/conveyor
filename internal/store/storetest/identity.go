package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func bootstrapOwner(t *testing.T, x Fixture) (context.Context, core.IdentityUser) {
	t.Helper()
	_, err := x.Backend.BootstrapIdentity(x.Context, config.FirstOperatorIdentity{OrganizationName: "Conformance", Email: "owner@example.test", DisplayName: "Owner"}, "conformance-bootstrap")
	requireOK(t, err)
	owner, err := x.Backend.VerifyPersonalAccessToken(x.Context, "conformance-bootstrap")
	requireOK(t, err)
	ctx := store.WithCredential(x.Context, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	// Bootstrap never writes bindings (DEC-75(4)), and the fixture workspace
	// exists before the deployment owner. The fixture therefore grants the
	// owner's operator binding explicitly instead of relying on healing.
	if caller, err := x.Backend.GetCallerIdentity(ctx, owner.ID, x.Workspace); err != nil || caller.Role != core.WorkspaceRoleOperator {
		_, err = x.Backend.GrantWorkspaceRole(ctx, owner.Email, x.Workspace, core.WorkspaceRoleOperator)
		requireOK(t, err)
	}
	return ctx, owner
}

func runMembership(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := bootstrapOwner(t, x)
	allowed, err := st.AuthorizeDeployment(ctx, owner.ID, core.CapabilityConfirmDocuments)
	requireOK(t, err)
	if !allowed {
		t.Fatal("bootstrap owner cannot administer deployment")
	}
	if err := st.RevokeWorkspaceRole(ctx, owner.ID, x.Workspace); !errors.Is(err, store.ErrLastWorkspaceOperator) {
		t.Fatalf("last operator guard=%v", err)
	}
	user, err := st.ProvisionIdentityUser(ctx, "member@example.test", "Member")
	requireOK(t, err)
	_, err = st.GrantWorkspaceRole(ctx, user.Email, x.Workspace, core.WorkspaceRoleExecutor)
	requireOK(t, err)
	allowed, err = st.AuthorizeWorkspace(ctx, user.ID, x.Workspace, core.CapabilityClaimWork)
	requireOK(t, err)
	if !allowed {
		t.Fatal("executor lacks claim capability")
	}
	allowed, err = st.AuthorizeWorkspace(ctx, user.ID, x.Workspace, core.CapabilityConfirmDocuments)
	requireOK(t, err)
	if allowed {
		t.Fatal("executor received operator capability")
	}
	workspaces, err := st.ListWorkspacesForUser(ctx, user.ID)
	requireOK(t, err)
	if len(workspaces) != 1 || workspaces[0].ID != x.Workspace {
		t.Fatal("membership workspace visibility differs")
	}
	members, err := st.ListWorkspaceMembers(ctx, owner.ID, x.Workspace)
	requireOK(t, err)
	if len(members) != 2 {
		t.Fatalf("members=%d", len(members))
	}
	requireOK(t, st.RevokeWorkspaceRole(ctx, user.ID, x.Workspace))
	allowed, err = st.AuthorizeWorkspace(ctx, user.ID, x.Workspace, core.CapabilityClaimWork)
	requireOK(t, err)
	if allowed {
		t.Fatal("revoked member can claim")
	}
	_, err = st.GrantWorkspaceRole(ctx, "invited@example.test", x.Workspace, core.WorkspaceRoleViewer)
	requireOK(t, err)
	invitations, err := st.ListWorkspaceInvitations(ctx, x.Workspace)
	requireOK(t, err)
	if len(invitations) != 1 {
		t.Fatalf("invitations=%d", len(invitations))
	}
	requireOK(t, st.RecordInvitationDelivery(ctx, "invited@example.test", "fallback"))
	requireOK(t, st.RevokeWorkspaceInvitation(ctx, "invited@example.test", x.Workspace))
	invitations, err = st.ListWorkspaceInvitations(ctx, x.Workspace)
	requireOK(t, err)
	if len(invitations) != 0 {
		t.Fatal("revoked invitation remains listed")
	}
	t.Run("GrantInputOrder", func(t *testing.T) { runGrantInputOrder(t, x, ctx, owner) })
	t.Run("MissingAppRemedy", func(t *testing.T) { runMissingAppRemedy(t, x, ctx) })
	t.Run("MembershipAuditEvents", func(t *testing.T) { runMembershipAuditEvents(t, x, ctx, owner) })
	t.Run("InstanceAdministrationOwnerOnly", func(t *testing.T) { runInstanceAdministrationOwnerOnly(t, x) })
	t.Run("WorkspaceCreatorAuthority", func(t *testing.T) { runWorkspaceCreatorAuthority(t, x) })
	t.Run("AuthorizeWorkspaceCapabilitiesMatchesSingleDecisions", func(t *testing.T) { runAuthorizeWorkspaceCapabilities(t, x, ctx) })
}

// runGrantInputOrder: every store refuses the same first input of a grant with
// one typed error and a fixed message, and writes nothing. The same address is
// then granted.
func runGrantInputOrder(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	const email, badEmail = "grant-order@example.test", "not an address"
	const badRole = core.WorkspaceRole("captain")
	credential, _ := store.CredentialFromContext(ctx)
	scoped := store.WithWorkspace(t.Context(), x.Workspace)
	acting := store.WithActor(scoped, store.ActorFromContext(ctx))
	stored := func() (int, int) {
		t.Helper()
		invitations, err := x.Backend.ListWorkspaceInvitations(ctx, x.Workspace)
		requireOK(t, err)
		return len(invitations), len(workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted"))
	}
	invitations, events := stored()
	for _, tc := range []struct {
		name, email, field, message string
		ctx                         context.Context
		role                        core.WorkspaceRole
		cause                       error
	}{
		{"missing actor", badEmail, store.GrantInputActor, "an actor is required", store.WithCredential(scoped, credential), badRole, store.ErrMissingActor},
		{"retired actor", badEmail, store.GrantInputActor, "an actor is required", store.WithActor(scoped, store.Actor{ID: "worker:1", Role: core.ActorWorker}), badRole, store.ErrRetiredWorkerActor},
		{"email", badEmail, store.GrantInputEmail, "email must be a valid normalized address", acting, badRole, nil},
		{"role", email, store.GrantInputRole, "role must be viewer, executor, contributor, maintainer, or operator", acting, badRole, nil},
		{"credential", email, store.GrantInputCredential, "authenticated user credential is required", acting, core.WorkspaceRoleViewer, nil},
	} {
		granted, err := x.Backend.GrantWorkspaceRole(tc.ctx, tc.email, x.Workspace, tc.role)
		var input *store.GrantInputError
		if !errors.As(err, &input) || input.Field != tc.field || input.Error() != tc.message {
			t.Fatalf("%s: error=%v, want the refused field %s: %s", tc.name, err, tc.field, tc.message)
		}
		if tc.cause != nil && !errors.Is(err, tc.cause) {
			t.Fatalf("%s: error=%v no longer matches %v", tc.name, err, tc.cause)
		}
		if granted != (core.MembershipGrant{}) {
			t.Fatalf("%s: a refused grant returned %+v", tc.name, granted)
		}
	}
	if _, err := x.Backend.GrantWorkspaceRole(ctx, email, x.Workspace+"-missing", core.WorkspaceRoleViewer); !errors.Is(err, store.ErrNotFound) || errors.As(err, new(*store.GrantInputError)) {
		t.Fatalf("missing workspace: error=%v, want not found and no refused input", err)
	}
	if gotInvitations, gotEvents := stored(); gotInvitations != invitations || gotEvents != events {
		t.Fatalf("refused grants changed invitations %d->%d or events %d->%d", invitations, gotInvitations, events, gotEvents)
	}
	granted, err := x.Backend.GrantWorkspaceRole(ctx, "  Grant-Order@Example.TEST ", x.Workspace, core.WorkspaceRoleViewer)
	requireOK(t, err)
	if gotInvitations, gotEvents := stored(); granted.Email != email || !granted.Invitation || gotInvitations != invitations+1 || gotEvents != events+1 {
		t.Fatalf("grant=%+v invitations %d->%d events %d->%d", granted, invitations, gotInvitations, events, gotEvents)
	}
	requireOK(t, x.Backend.RevokeWorkspaceInvitation(ctx, email, x.Workspace))
}

// runMissingAppRemedy: a workspace without a GitHub App keeps the advice to
// connect one. The GitHub client learns that from the store's status read, so a
// store that offers none would answer a plain failure here.
func runMissingAppRemedy(t *testing.T, x Fixture, ctx context.Context) {
	ctx = store.WithWorkspace(ctx, x.Workspace)
	status, err := x.Backend.GetWorkspaceGitHubAppStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.Connected {
		t.Fatal("the fixture workspace has an App")
	}
	if _, err := x.Backend.GetWorkspaceGitHubAppForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("read of a missing App: %v, want not found", err)
	}
	token, err := (&github.AppClient{}).WorkspaceToken(ctx, x.Backend, x.Workspace)
	if token != "" || err == nil || err.Error() != github.AppPermission(x.Workspace).Error() || github.ErrorCategory(err) != github.ForgePermission {
		t.Fatalf("token of a missing App: returned=%t category=%q err=%v", token != "", github.ErrorCategory(err), err)
	}
}

// runAuthorizeWorkspaceCapabilities proves every batched entry equals the
// single decision for each role, a missing, revoked, or foreign binding, and
// an empty request (component-identity-membership, Capability batches).
func runAuthorizeWorkspaceCapabilities(t *testing.T, x Fixture, ctx context.Context) {
	st := x.Backend
	capabilities := []core.Capability{core.CapabilityOperateGates, core.CapabilityRecoverWork, core.CapabilityRequestChanges, core.CapabilityConfirmDocuments, core.CapabilityClaimWork, core.CapabilityViewWorkspace}
	check := func(label, userID, workspaceID string) {
		t.Helper()
		batch, err := st.AuthorizeWorkspaceCapabilities(ctx, userID, workspaceID, capabilities)
		requireOK(t, err)
		if len(batch) != len(capabilities) {
			t.Fatalf("%s: %d decisions for %d capabilities", label, len(batch), len(capabilities))
		}
		for _, capability := range capabilities {
			single, singleErr := st.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
			requireOK(t, singleErr)
			if batch[capability] != single {
				t.Fatalf("%s %s: batch=%v single=%v", label, capability, batch[capability], single)
			}
			users, usersErr := st.AuthorizeWorkspaceUsers(ctx, []string{userID, "missing-user"}, workspaceID, capability)
			requireOK(t, usersErr)
			if len(users) != 2 || users[userID] != single || users["missing-user"] {
				t.Fatalf("%s %s: users=%v single=%v", label, capability, users, single)
			}
		}
	}
	t.Run("BatchPermissionLists", func(t *testing.T) { runBatchPermissionLists(t, x, ctx) })
	user, err := st.ProvisionIdentityUser(ctx, "capability-batch@example.test", "Capability batch")
	requireOK(t, err)
	check("missing binding", user.ID, x.Workspace)
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		_, err = st.GrantWorkspaceRole(ctx, user.Email, x.Workspace, role)
		requireOK(t, err)
		check(string(role), user.ID, x.Workspace)
		check(string(role)+" in a foreign workspace", user.ID, "capability-batch-foreign")
	}
	requireOK(t, st.RevokeWorkspaceRole(ctx, user.ID, x.Workspace))
	check("revoked binding", user.ID, x.Workspace)
	empty, err := st.AuthorizeWorkspaceCapabilities(ctx, user.ID, x.Workspace, nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty request = %v, %v", empty, err)
	}
}

// runBatchPermissionLists reads the gate permission for lists of people and
// compares every answer with a literal value, so a wrong answer that the
// single decision shares cannot hide.
func runBatchPermissionLists(t *testing.T, x Fixture, ctx context.Context) {
	st := x.Backend
	member := func(name string, role core.WorkspaceRole, gates bool) string {
		t.Helper()
		user, err := st.ProvisionIdentityUser(ctx, "batch-permission-"+name+"@example.test", "Batch permission "+name)
		requireOK(t, err)
		_, err = st.GrantWorkspaceRole(ctx, user.Email, x.Workspace, role)
		requireOK(t, err)
		for capability, want := range map[core.Capability]bool{core.CapabilityViewWorkspace: true, core.CapabilityOperateGates: gates} {
			allowed, err := st.AuthorizeWorkspace(ctx, user.ID, x.Workspace, capability)
			requireOK(t, err)
			if allowed != want {
				t.Fatalf("%s %s = %v, want %v", name, capability, allowed, want)
			}
		}
		return user.ID
	}
	operator := member("operator", core.WorkspaceRoleOperator, true)
	viewer := member("viewer", core.WorkspaceRoleViewer, false)
	const missing = "batch-permission-missing"
	for _, tc := range []struct {
		name  string
		users []string
		want  map[string]bool
	}{
		{"Empty", nil, map[string]bool{}},
		{"Allowed", []string{operator}, map[string]bool{operator: true}},
		{"Viewer", []string{operator, viewer}, map[string]bool{operator: true, viewer: false}},
		{"Missing", []string{operator, missing}, map[string]bool{operator: true, missing: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := st.AuthorizeWorkspaceUsers(ctx, tc.users, x.Workspace, core.CapabilityOperateGates)
			requireOK(t, err)
			if got == nil {
				t.Fatal("answers are a nil map")
			}
			if len(got) != len(tc.want) {
				t.Fatalf("answers = %v, want %d", got, len(tc.want))
			}
			for userID, want := range tc.want {
				allowed, ok := got[userID]
				if !ok {
					t.Fatalf("answers = %v, want an entry for %s", got, userID)
				}
				if allowed != want {
					t.Fatalf("answer for %s = %v, want %v", userID, allowed, want)
				}
			}
		})
	}
}

func runInvitationSessions(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, _ := bootstrapOwner(t, x)
	if _, err := st.IssueSignInLink(ctx, "unknown@example.test"); err == nil {
		t.Fatal("sign-in created an uninvited account")
	}
	_, err := st.GrantWorkspaceRole(ctx, "invited@example.test", x.Workspace, core.WorkspaceRoleExecutor)
	requireOK(t, err)
	link, err := st.IssueSignInLink(ctx, "invited@example.test")
	requireOK(t, err)
	session, user, err := st.RedeemSignInLink(ctx, link.Value)
	requireOK(t, err)
	if _, _, err := st.RedeemSignInLink(ctx, link.Value); err == nil {
		t.Fatal("sign-in link was reusable")
	}
	auth, err := st.VerifyDashboardSession(ctx, session.Value)
	requireOK(t, err)
	if auth.OwnerUserID != user.ID {
		t.Fatal("session owner differs")
	}
	profile, err := st.SetOwnDisplayName(ctx, user.ID, session.ID, "Updated")
	requireOK(t, err)
	if profile.DisplayName != "Updated" {
		t.Fatal("display name did not change")
	}
	requireOK(t, st.SetOwnPassword(ctx, user.ID, session.ID, "", "conformance password one"))
	passwordSession, _, err := st.SignInWithPassword(ctx, user.Email, "conformance password one")
	requireOK(t, err)
	if err := st.SetOwnPassword(ctx, user.ID, passwordSession.ID, "wrong", "conformance password two"); !errors.Is(err, store.ErrInvalidCurrentPassword) {
		t.Fatalf("password proof error=%v", err)
	}
	requireOK(t, st.RevokeDashboardSession(ctx, user.ID, passwordSession.ID))
	if _, err := st.VerifyDashboardSession(ctx, passwordSession.Value); err == nil {
		t.Fatal("revoked session authenticates")
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "conformance-bootstrap")
	requireOK(t, err)
	t.Run("HostLocalIssueLinkAdmission", func(t *testing.T) { runHostLocalIssueLinkAdmission(t, x, ctx, owner) })
	t.Run("ScopedResend", func(t *testing.T) { runScopedResend(t, x, ctx, owner) })
	t.Run("RevokedInvitationLinks", func(t *testing.T) { runRevokedInvitationLinks(t, x, ctx, owner) })
	t.Run("RedeemCause", func(t *testing.T) { runRedeemCause(t, x, ctx, owner) })
	t.Run("RedemptionActor", func(t *testing.T) { runRedemptionActor(t, x, ctx, owner) })
	t.Run("ResendSerialization", func(t *testing.T) { runResendSerialization(t, x, ctx) })
	t.Run("SessionRefresh", func(t *testing.T) { runSessionRefresh(t, x, ctx) })
}

// sessionStages counts the dashboard-session identity hook stages reached
// through contexts it hooks, so cases observe actual refresh attempts and
// winning writes rather than inferring them from returned times.
type sessionStages struct {
	mu     sync.Mutex
	counts map[string]int
}

func (s *sessionStages) hook(ctx context.Context) context.Context {
	return store.WithIdentityTestHook(ctx, func(stage string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.counts == nil {
			s.counts = map[string]int{}
		}
		s.counts[stage]++
		return nil
	})
}

func (s *sessionStages) count(stage string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[stage]
}

// runSessionRefresh proves the read-first dashboard-session verification:
// no write inside the refresh interval, exactly one winning extension of a
// stale session even under a concurrent burst, refusal of revoked, expired,
// and deactivated sessions on the next use including between the read and
// the refresh, and operator scope from live bindings on every call
// (component-identity-membership). Interleavings use the identity test hook
// and channels, never sleeps.
func runSessionRefresh(t *testing.T, x Fixture, ctx context.Context) {
	if x.SeedDashboardSessionTimes == nil || x.DashboardSessionTimes == nil {
		t.Fatal("conformance fixture must provide SeedDashboardSessionTimes and DashboardSessionTimes for the session refresh cases")
	}
	st := x.Backend
	signIn := func(t *testing.T, email string) (core.DashboardSession, core.IdentityUser) {
		t.Helper()
		_, err := st.GrantWorkspaceRole(ctx, email, x.Workspace, core.WorkspaceRoleExecutor)
		requireOK(t, err)
		link, err := st.IssueSignInLink(ctx, email)
		requireOK(t, err)
		session, user, err := st.RedeemSignInLink(ctx, link.Value)
		requireOK(t, err)
		return session, user
	}
	const stale, nearExpiry = 10 * time.Minute, time.Hour
	requireRefusal := func(t *testing.T, err error, what string) {
		t.Helper()
		if !errors.Is(err, core.ErrInvalidCredential) {
			t.Fatalf("%s: verification err=%v, want invalid credential", what, err)
		}
	}

	t.Run("Fresh", func(t *testing.T) {
		unused, _ := signIn(t, "session-fresh@example.test")
		used, _ := signIn(t, "session-fresh-used@example.test")
		x.SeedDashboardSessionTimes(t, ctx, used.ID, time.Minute, 6*24*time.Hour)
		for _, session := range []core.DashboardSession{unused, used} {
			stages := &sessionStages{}
			lastUsed, expires := x.DashboardSessionTimes(t, ctx, session.ID)
			for call := 1; call <= 2; call++ {
				auth, err := st.VerifyDashboardSession(stages.hook(ctx), session.Value)
				requireOK(t, err)
				if auth.ID != session.ID || auth.Method != core.CredentialMethodSession || !auth.SessionExpiresAt.IsZero() {
					t.Fatalf("fresh verification %d=%+v, want the session with zero refresh output", call, auth)
				}
			}
			if stages.count(store.IdentityHookSessionRead) != 2 || stages.count(store.IdentityHookSessionRefreshing) != 0 || stages.count(store.IdentityHookSessionRefreshed) != 0 {
				t.Fatalf("fresh verification stages=%v, want two reads and no refresh attempt", stages.counts)
			}
			if gotUsed, gotExpires := x.DashboardSessionTimes(t, ctx, session.ID); !gotUsed.Equal(lastUsed) || !gotExpires.Equal(expires) {
				t.Fatalf("fresh verification moved stored times from (%s,%s) to (%s,%s)", lastUsed, expires, gotUsed, gotExpires)
			}
		}
	})

	t.Run("Stale", func(t *testing.T) {
		session, _ := signIn(t, "session-stale@example.test")
		x.SeedDashboardSessionTimes(t, ctx, session.ID, stale, nearExpiry)
		seededUse, _ := x.DashboardSessionTimes(t, ctx, session.ID)
		stages := &sessionStages{}
		auth, err := st.VerifyDashboardSession(stages.hook(ctx), session.Value)
		requireOK(t, err)
		lastUsed, expires := x.DashboardSessionTimes(t, ctx, session.ID)
		if stages.count(store.IdentityHookSessionRefreshed) != 1 || auth.SessionExpiresAt.IsZero() || !auth.SessionExpiresAt.Equal(expires) {
			t.Fatalf("stale verification stages=%v output=%s stored=%s, want one refresh returning the stored expiry", stages.counts, auth.SessionExpiresAt, expires)
		}
		if time.Until(expires) < 6*24*time.Hour+23*time.Hour || !lastUsed.After(seededUse) {
			t.Fatalf("stale verification stored (%s,%s), want a moved last use and a seven-day expiry", lastUsed, expires)
		}
		again, err := st.VerifyDashboardSession(stages.hook(ctx), session.Value)
		requireOK(t, err)
		if stages.count(store.IdentityHookSessionRefreshing) != 1 || stages.count(store.IdentityHookSessionRefreshed) != 1 || !again.SessionExpiresAt.IsZero() {
			t.Fatalf("second verification stages=%v output=%s, want no further refresh", stages.counts, again.SessionExpiresAt)
		}
	})

	t.Run("ConcurrentStale", func(t *testing.T) {
		session, user := signIn(t, "session-burst@example.test")
		x.SeedDashboardSessionTimes(t, ctx, session.ID, stale, nearExpiry)
		const callers = 4
		stages := &sessionStages{}
		arrived, release := make(chan struct{}, callers), make(chan struct{})
		held := store.WithIdentityTestHook(ctx, func(stage string) error {
			stages.mu.Lock()
			if stages.counts == nil {
				stages.counts = map[string]int{}
			}
			stages.counts[stage]++
			stages.mu.Unlock()
			if stage == store.IdentityHookSessionRead {
				arrived <- struct{}{}
				<-release
			}
			return nil
		})
		type outcome struct {
			auth core.AuthenticatedCredential
			err  error
		}
		results := make(chan outcome, callers)
		for range callers {
			go func() {
				auth, err := st.VerifyDashboardSession(held, session.Value)
				results <- outcome{auth, err}
			}()
		}
		for range callers {
			<-arrived
		}
		close(release)
		var winners []time.Time
		for range callers {
			result := <-results
			requireOK(t, result.err)
			if result.auth.OwnerUserID != user.ID {
				t.Fatalf("burst verification owner=%q, want %q", result.auth.OwnerUserID, user.ID)
			}
			if !result.auth.SessionExpiresAt.IsZero() {
				winners = append(winners, result.auth.SessionExpiresAt)
			}
		}
		_, expires := x.DashboardSessionTimes(t, ctx, session.ID)
		if stages.count(store.IdentityHookSessionRefreshed) != 1 || len(winners) != 1 || !winners[0].Equal(expires) {
			t.Fatalf("burst stages=%v winners=%v stored=%s, want exactly one winning refresh returning the stored expiry", stages.counts, winners, expires)
		}
	})

	t.Run("RefusedNextUse", func(t *testing.T) {
		expired, _ := signIn(t, "session-expired@example.test")
		x.SeedDashboardSessionTimes(t, ctx, expired.ID, time.Minute, -time.Minute)
		_, err := st.VerifyDashboardSession(ctx, expired.Value)
		requireRefusal(t, err, "expired session")

		revoked, revokedUser := signIn(t, "session-revoked@example.test")
		_, err = st.VerifyDashboardSession(ctx, revoked.Value)
		requireOK(t, err)
		requireOK(t, st.RevokeDashboardSession(ctx, revokedUser.ID, revoked.ID))
		_, err = st.VerifyDashboardSession(ctx, revoked.Value)
		requireRefusal(t, err, "revoked session")

		deactivated, deactivatedUser := signIn(t, "session-deactivated@example.test")
		_, err = st.VerifyDashboardSession(ctx, deactivated.Value)
		requireOK(t, err)
		deactivateUser(t, x, ctx, deactivatedUser.ID)
		_, err = st.VerifyDashboardSession(ctx, deactivated.Value)
		requireRefusal(t, err, "deactivated owner")
	})

	t.Run("RefusedDuringRefresh", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			change func(t *testing.T, session core.DashboardSession, user core.IdentityUser)
		}{
			{"Revoked", func(t *testing.T, session core.DashboardSession, user core.IdentityUser) {
				requireOK(t, st.RevokeDashboardSession(ctx, user.ID, session.ID))
			}},
			{"Deactivated", func(t *testing.T, _ core.DashboardSession, user core.IdentityUser) {
				deactivateUser(t, x, ctx, user.ID)
			}},
			{"Expired", func(t *testing.T, session core.DashboardSession, _ core.IdentityUser) {
				x.SeedDashboardSessionTimes(t, ctx, session.ID, stale, -time.Minute)
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				session, user := signIn(t, "session-race-"+strings.ToLower(test.name)+"@example.test")
				x.SeedDashboardSessionTimes(t, ctx, session.ID, stale, nearExpiry)
				stages := &sessionStages{}
				reached, release := make(chan struct{}), make(chan struct{})
				held := store.WithIdentityTestHook(ctx, func(stage string) error {
					stages.mu.Lock()
					if stages.counts == nil {
						stages.counts = map[string]int{}
					}
					stages.counts[stage]++
					stages.mu.Unlock()
					if stage == store.IdentityHookSessionRead {
						close(reached)
						<-release
					}
					return nil
				})
				done := make(chan error, 1)
				go func() {
					_, err := st.VerifyDashboardSession(held, session.Value)
					done <- err
				}()
				<-reached
				test.change(t, session, user)
				close(release)
				requireRefusal(t, <-done, test.name+" between read and refresh")
				if stages.count(store.IdentityHookSessionRefreshed) != 0 {
					t.Fatalf("%s session was refreshed: stages=%v", test.name, stages.counts)
				}
			})
		}
	})

	t.Run("OperatorScopeFollowsBindings", func(t *testing.T) {
		session, user := signIn(t, "session-scope@example.test")
		stages := &sessionStages{}
		requireScope := func(t *testing.T, want core.CredentialScope) {
			t.Helper()
			auth, err := st.VerifyDashboardSession(stages.hook(ctx), session.Value)
			requireOK(t, err)
			if auth.Scope != want {
				t.Fatalf("session scope=%q, want %q", auth.Scope, want)
			}
		}
		requireScope(t, core.CredentialScopeUser)
		_, err := st.GrantWorkspaceRole(ctx, user.Email, x.Workspace, core.WorkspaceRoleOperator)
		requireOK(t, err)
		requireScope(t, core.CredentialScopeOperator)
		_, err = st.GrantWorkspaceRole(ctx, user.Email, x.Workspace, core.WorkspaceRoleExecutor)
		requireOK(t, err)
		requireScope(t, core.CredentialScopeUser)
		if stages.count(store.IdentityHookSessionRefreshing) != 0 {
			t.Fatalf("scope verifications left the refresh interval: stages=%v", stages.counts)
		}
	})
}

func runTokens(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := bootstrapOwner(t, x)
	issued, err := st.IssueOwnPersonalAccessToken(ctx, owner.ID, "conformance")
	requireOK(t, err)
	user, err := st.VerifyPersonalAccessToken(ctx, issued.Value)
	requireOK(t, err)
	if user.ID != owner.ID {
		t.Fatal("PAT owner differs")
	}
	listed, err := st.ListOwnPersonalAccessTokens(ctx, owner.ID)
	requireOK(t, err)
	if !slices.ContainsFunc(listed, func(token core.PersonalAccessToken) bool { return token.ID == issued.ID }) {
		t.Fatal("issued PAT absent")
	}
	if _, err := st.RevokeOwnPersonalAccessToken(ctx, "foreign", issued.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign PAT revocation=%v", err)
	}
	_, err = st.RevokeOwnPersonalAccessToken(ctx, owner.ID, issued.ID)
	requireOK(t, err)
	if _, err := st.VerifyPersonalAccessToken(ctx, issued.Value); err == nil {
		t.Fatal("revoked PAT authenticates")
	}
	t.Run("CredentialUseStamp", func(t *testing.T) { runCredentialUseStamp(t, x, ctx, owner) })
	t.Run("RetiredAgentCredential", func(t *testing.T) { runRetiredAgentCredential(t, x, ctx, owner) })
}

// runRetiredAgentCredential proves the end of the agent credential class on
// every backend. A stored agent row is refused whether or not it carries
// revoked_at, with the error an unknown credential gets, and is never stamped.
// The row and its owner stay readable. A person's own token and dashboard
// session keep authenticating (req-security-boundaries AC-1.3, AC-2.1; DEC-116(1)
// to (3); component-identity-membership invariant 35).
func runRetiredAgentCredential(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	if x.SeedStoredAgentCredential == nil {
		t.Fatal("conformance fixture must provide SeedStoredAgentCredential for the retired agent credential cases")
	}
	st := x.Backend
	liveID, liveValue := x.SeedStoredAgentCredential(t, ctx, owner.ID, "retired live", false)
	revokedID, revokedValue := x.SeedStoredAgentCredential(t, ctx, owner.ID, "retired revoked", true)
	_, unknownErr := st.VerifyCredential(ctx, "cv_agent_agt_unknown_fixture-value")
	if !errors.Is(unknownErr, core.ErrInvalidCredential) {
		t.Fatalf("unknown credential err=%v, want invalid credential", unknownErr)
	}

	t.Run("RefusedWithNoKindSpecificCode", func(t *testing.T) {
		for _, test := range []struct{ name, id, value string }{
			{"revoked_at NULL", liveID, liveValue},
			{"revoked_at set", revokedID, revokedValue},
		} {
			_, err := st.VerifyCredential(ctx, test.value)
			if !errors.Is(err, core.ErrInvalidCredential) || err.Error() != unknownErr.Error() {
				t.Fatalf("%s: VerifyCredential err=%v, want the unknown credential's %v", test.name, err, unknownErr)
			}
			if _, err := st.VerifyPersonalAccessToken(ctx, test.value); !errors.Is(err, core.ErrInvalidCredential) || err.Error() != unknownErr.Error() {
				t.Fatalf("%s: VerifyPersonalAccessToken err=%v, want the unknown credential's %v", test.name, err, unknownErr)
			}
			if used := x.CredentialLastUsed(t, ctx, test.id); !used.IsZero() {
				t.Fatalf("%s: refused credential was stamped at %s", test.name, used)
			}
		}
	})

	t.Run("OutOfSelfService", func(t *testing.T) {
		listed, err := st.ListOwnPersonalAccessTokens(ctx, owner.ID)
		requireOK(t, err)
		if slices.ContainsFunc(listed, func(token core.PersonalAccessToken) bool { return token.ID == liveID || token.ID == revokedID }) {
			t.Fatal("self-service listing shows an agent row")
		}
		if _, err := st.RevokeOwnPersonalAccessToken(ctx, owner.ID, liveID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("self-service revocation of an agent row err=%v, want not found", err)
		}
	})

	t.Run("OwnersResolve", func(t *testing.T) {
		pat, err := st.IssueOwnPersonalAccessToken(ctx, owner.ID, "resolution")
		requireOK(t, err)
		other, err := st.ProvisionIdentityUser(ctx, "retired-other@example.test", "Retired Other")
		requireOK(t, err)
		otherID, _ := x.SeedStoredAgentCredential(t, ctx, other.ID, "retired other", true)
		owners, err := st.AgentActorOwners(ctx, []string{liveID, revokedID, otherID, pat.ID, "agt_unknown"})
		requireOK(t, err)
		want := map[string]string{liveID: owner.ID, revokedID: owner.ID, otherID: other.ID}
		if !maps.Equal(owners, want) {
			t.Fatalf("owners=%v, want %v: a person's token and an unknown ID resolve to nothing", owners, want)
		}
		deactivateUser(t, x, ctx, other.ID)
		owners, err = st.AgentActorOwners(ctx, []string{otherID})
		requireOK(t, err)
		if owners[otherID] != other.ID {
			t.Fatalf("deactivated owner's act no longer resolves: %v", owners)
		}
		owners, err = st.AgentActorOwners(ctx, nil)
		requireOK(t, err)
		if len(owners) != 0 {
			t.Fatalf("empty read returned %v", owners)
		}
	})

	t.Run("ActsDisplayTheirOwner", func(t *testing.T) { runRetiredAgentActsDisplayOwner(t, x, owner, revokedID) })

	t.Run("PersonalCredentialsKeepWorking", func(t *testing.T) {
		pat, err := st.IssueOwnPersonalAccessToken(ctx, owner.ID, "still working")
		requireOK(t, err)
		auth, err := st.VerifyCredential(ctx, pat.Value)
		requireOK(t, err)
		if auth.ID != pat.ID || auth.OwnerUserID != owner.ID || auth.Kind != core.CredentialUser {
			t.Fatalf("personal token verified as %+v", auth)
		}
		user, err := st.VerifyPersonalAccessToken(ctx, pat.Value)
		requireOK(t, err)
		if user.ID != owner.ID {
			t.Fatalf("personal token resolved to user %q", user.ID)
		}
		link, err := st.IssueSignInLink(ctx, owner.Email)
		requireOK(t, err)
		session, _, err := st.RedeemSignInLink(ctx, link.Value)
		requireOK(t, err)
		sessionAuth, err := st.VerifyDashboardSession(ctx, session.Value)
		requireOK(t, err)
		if sessionAuth.OwnerUserID != owner.ID || sessionAuth.Kind != core.CredentialUser || sessionAuth.Method != core.CredentialMethodSession {
			t.Fatalf("dashboard session verified as %+v", sessionAuth)
		}
	})
}

// runRetiredAgentActsDisplayOwner proves AC-1.3 where the actor is displayed, over
// the real REST handler on every backend. An act under a revoked agent credential
// stays readable and names its owner on each surface. An unknown agent:<id> and a
// review round's agent actor stay readable, keep their recorded actor, and invent
// no owner (req-security-boundaries AC-1.3; DEC-116(3)).
func runRetiredAgentActsDisplayOwner(t *testing.T, x Fixture, owner core.IdentityUser, revokedID string) {
	if x.LineageHTTP == nil {
		t.Fatal("conformance fixture must provide LineageHTTP for the retired agent act display")
	}
	handler := x.LineageHTTP(t)
	st, repo := x.Backend, x.Config.Repos[0].Name
	file := func(t *testing.T, actor store.Actor) string {
		t.Helper()
		id := core.NewTaskID()
		ctx := store.WithActor(x.Context, actor)
		requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: x.Workspace, Source: "mcp", Title: "Act " + id, Body: "Body", Repo: repo, BaseBranch: "main", Branch: "conveyor/task-" + id, PolicyVersion: 1, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}))
		requireOK(t, st.CreateIntervention(ctx, core.Intervention{TaskID: id, Action: core.InterventionRedirect, ActorID: actor.ID, ActorRole: actor.Role, ReasonCode: "fixture", Comment: "act", At: time.Now().UTC()}))
		return id
	}
	get := func(t *testing.T, path string) []byte {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+LineageHTTPToken)
		request.Header.Set("X-Workspace-ID", x.Workspace)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}
	type attributed struct {
		Kind       string `json:"kind"`
		ActorID    string `json:"actor_id"`
		OwnerUser  string `json:"actor_owner_user_id"`
		ReasonCode string `json:"reason_code"`
	}
	for _, test := range []struct {
		name      string
		actor     store.Actor
		wantOwner string
	}{
		{"revoked credential", store.Actor{ID: store.AgentActorID(revokedID), Role: core.ActorAgent}, owner.ID},
		{"unknown credential", store.Actor{ID: store.AgentActorID("agt_never_stored"), Role: core.ActorAgent}, ""},
		{"review round", store.Actor{ID: store.ReviewRoundActorID(1), Role: core.ActorAgent}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := file(t, test.actor)
			require := func(t *testing.T, surface string, got attributed) {
				t.Helper()
				if got.ActorID != test.actor.ID || got.OwnerUser != test.wantOwner {
					t.Fatalf("%s: actor=%q owner=%q, want %q and %q", surface, got.ActorID, got.OwnerUser, test.actor.ID, test.wantOwner)
				}
			}
			created := func(t *testing.T, surface string, events []attributed) {
				t.Helper()
				for _, event := range events {
					if event.Kind == "task.created" {
						require(t, surface, event)
						return
					}
				}
				t.Fatalf("%s: no task.created in %+v", surface, events)
			}
			var events []attributed
			requireOK(t, json.Unmarshal(get(t, "/v1/tasks/"+id+"/events"), &events))
			created(t, "events", events)
			var complete struct {
				Events        []attributed `json:"events"`
				Interventions []attributed `json:"interventions"`
			}
			requireOK(t, json.Unmarshal(get(t, "/v1/tasks/"+id+"/activity"), &complete))
			created(t, "complete activity", complete.Events)
			if len(complete.Interventions) != 1 {
				t.Fatalf("interventions=%+v", complete.Interventions)
			}
			require(t, "complete activity intervention", complete.Interventions[0])
			var history struct {
				Events []attributed `json:"events"`
			}
			requireOK(t, json.Unmarshal(get(t, "/v1/tasks/"+id+"/history"), &history))
			created(t, "history", history.Events)
			var bounded struct {
				Summaries struct {
					Creator attributed `json:"creator"`
				} `json:"summaries"`
			}
			requireOK(t, json.Unmarshal(get(t, "/v1/tasks/"+id+"/activity?view=bounded"), &bounded))
			require(t, "bounded creator summary", bounded.Summaries.Creator)
			var interventions []attributed
			requireOK(t, json.Unmarshal(get(t, "/v1/tasks/"+id+"/interventions"), &interventions))
			if len(interventions) != 1 {
				t.Fatalf("intervention list=%+v", interventions)
			}
			require(t, "interventions", interventions[0])
		})
	}
}

// runCredentialUseStamp proves read-first bearer verification: a credential
// used within the stamp interval is verified with no write, a stale or unused
// one is stamped exactly once even under a concurrent burst, and a revoked
// credential or deactivated owner is refused on the next use, inside the
// interval and between the read and the stamp
// (component-identity-membership; req-security-boundaries AC-2.1, AC-2.3).
// Interleavings use the identity test hook and channels, never sleeps.
func runCredentialUseStamp(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	if x.SeedCredentialLastUsed == nil || x.CredentialLastUsed == nil {
		t.Fatal("conformance fixture must provide SeedCredentialLastUsed and CredentialLastUsed for the credential use-stamp cases")
	}
	st := x.Backend
	type credential struct {
		id, value string
		user      core.IdentityUser
	}
	provision := func(t *testing.T, email string) core.IdentityUser {
		t.Helper()
		user, err := st.ProvisionIdentityUser(ctx, email, "Stamp")
		requireOK(t, err)
		return user
	}
	personal := func(t *testing.T, user core.IdentityUser) credential {
		t.Helper()
		issued, err := st.IssueOwnPersonalAccessToken(ctx, user.ID, "stamp")
		requireOK(t, err)
		return credential{id: issued.ID, value: issued.Value, user: user}
	}
	verify := func(t *testing.T, ctx context.Context, c credential) {
		t.Helper()
		auth, err := st.VerifyCredential(ctx, c.value)
		requireOK(t, err)
		if auth.ID != c.id || auth.OwnerUserID != c.user.ID || auth.Method != core.CredentialMethodBearer {
			t.Fatalf("verification=%+v, want credential %q of %q by bearer", auth, c.id, c.user.ID)
		}
	}
	requireRefusal := func(t *testing.T, err error, what string) {
		t.Helper()
		if !errors.Is(err, core.ErrInvalidCredential) {
			t.Fatalf("%s: verification err=%v, want invalid credential", what, err)
		}
	}
	const stale = 10 * time.Minute

	t.Run("Unused", func(t *testing.T) {
		c := personal(t, provision(t, "stamp-unused@example.test"))
		if used := x.CredentialLastUsed(t, ctx, c.id); !used.IsZero() {
			t.Fatalf("issued credential last use=%s, want unset", used)
		}
		stages := &sessionStages{}
		verify(t, stages.hook(ctx), c)
		verify(t, stages.hook(ctx), c)
		if stages.count(store.IdentityHookCredentialRead) != 2 || stages.count(store.IdentityHookCredentialStamping) != 1 || stages.count(store.IdentityHookCredentialStamped) != 1 {
			t.Fatalf("unused verification stages=%v, want two reads and one stamp", stages.counts)
		}
		if used := x.CredentialLastUsed(t, ctx, c.id); used.IsZero() {
			t.Fatal("unused credential was not stamped")
		}
	})

	t.Run("Fresh", func(t *testing.T) {
		for _, c := range []credential{personal(t, provision(t, "stamp-fresh@example.test")), personal(t, owner)} {
			x.SeedCredentialLastUsed(t, ctx, c.id, 10*time.Second)
			before := x.CredentialLastUsed(t, ctx, c.id)
			stages := &sessionStages{}
			verify(t, stages.hook(ctx), c)
			verify(t, stages.hook(ctx), c)
			if stages.count(store.IdentityHookCredentialRead) != 2 || stages.count(store.IdentityHookCredentialStamping) != 0 {
				t.Fatalf("fresh verification stages=%v, want two reads and no stamp attempt", stages.counts)
			}
			if after := x.CredentialLastUsed(t, ctx, c.id); !after.Equal(before) {
				t.Fatalf("fresh verification moved last use from %s to %s", before, after)
			}
		}
	})

	t.Run("Stale", func(t *testing.T) {
		c := personal(t, provision(t, "stamp-stale@example.test"))
		x.SeedCredentialLastUsed(t, ctx, c.id, stale)
		before := x.CredentialLastUsed(t, ctx, c.id)
		stages := &sessionStages{}
		verify(t, stages.hook(ctx), c)
		after := x.CredentialLastUsed(t, ctx, c.id)
		if stages.count(store.IdentityHookCredentialStamped) != 1 || !after.After(before) {
			t.Fatalf("stale verification stages=%v last use %s->%s, want one stamp moving it", stages.counts, before, after)
		}
		verify(t, stages.hook(ctx), c)
		if stages.count(store.IdentityHookCredentialStamping) != 1 || !x.CredentialLastUsed(t, ctx, c.id).Equal(after) {
			t.Fatalf("second verification stages=%v, want no further stamp", stages.counts)
		}
	})

	t.Run("ConcurrentStale", func(t *testing.T) {
		c := personal(t, provision(t, "stamp-burst@example.test"))
		x.SeedCredentialLastUsed(t, ctx, c.id, stale)
		const callers = 4
		stages := &sessionStages{}
		arrived, release := make(chan struct{}, callers), make(chan struct{})
		held := store.WithIdentityTestHook(ctx, func(stage string) error {
			stages.mu.Lock()
			if stages.counts == nil {
				stages.counts = map[string]int{}
			}
			stages.counts[stage]++
			stages.mu.Unlock()
			if stage == store.IdentityHookCredentialRead {
				arrived <- struct{}{}
				<-release
			}
			return nil
		})
		results := make(chan error, callers)
		for range callers {
			go func() {
				auth, err := st.VerifyCredential(held, c.value)
				if err == nil && (auth.ID != c.id || auth.OwnerUserID != c.user.ID) {
					err = fmt.Errorf("burst verification=%+v, want credential %q", auth, c.id)
				}
				results <- err
			}()
		}
		for range callers {
			<-arrived
		}
		close(release)
		for range callers {
			requireOK(t, <-results)
		}
		if stages.count(store.IdentityHookCredentialStamped) != 1 {
			t.Fatalf("burst stages=%v, want exactly one winning stamp", stages.counts)
		}
	})

	t.Run("RefusedNextUse", func(t *testing.T) {
		revokedUser := provision(t, "stamp-revoked@example.test")
		token := personal(t, revokedUser)
		verify(t, ctx, token)
		_, err := st.RevokeOwnPersonalAccessToken(ctx, revokedUser.ID, token.id)
		requireOK(t, err)
		_, err = st.VerifyCredential(ctx, token.value)
		requireRefusal(t, err, "revoked credential inside the stamp interval")

		deactivatedUser := provision(t, "stamp-deactivated@example.test")
		token = personal(t, deactivatedUser)
		verify(t, ctx, token)
		deactivateUser(t, x, ctx, deactivatedUser.ID)
		_, err = st.VerifyCredential(ctx, token.value)
		requireRefusal(t, err, "deactivated owner's credential inside the stamp interval")
	})

	t.Run("RefusedDuringStamp", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			change func(t *testing.T, c credential)
		}{
			{"Revoked", func(t *testing.T, c credential) {
				_, err := st.RevokeOwnPersonalAccessToken(ctx, c.user.ID, c.id)
				requireOK(t, err)
			}},
			{"Deactivated", func(t *testing.T, c credential) {
				deactivateUser(t, x, ctx, c.user.ID)
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				c := personal(t, provision(t, "stamp-race-"+strings.ToLower(test.name)+"@example.test"))
				x.SeedCredentialLastUsed(t, ctx, c.id, stale)
				stages := &sessionStages{}
				reached, release := make(chan struct{}), make(chan struct{})
				held := store.WithIdentityTestHook(ctx, func(stage string) error {
					stages.mu.Lock()
					if stages.counts == nil {
						stages.counts = map[string]int{}
					}
					stages.counts[stage]++
					stages.mu.Unlock()
					if stage == store.IdentityHookCredentialRead {
						close(reached)
						<-release
					}
					return nil
				})
				done := make(chan error, 1)
				go func() {
					_, err := st.VerifyCredential(held, c.value)
					done <- err
				}()
				<-reached
				test.change(t, c)
				close(release)
				requireRefusal(t, <-done, test.name+" between read and stamp")
				if stages.count(store.IdentityHookCredentialStamped) != 0 {
					t.Fatalf("%s credential was stamped: stages=%v", test.name, stages.counts)
				}
			})
		}
	})
}

// workspaceEventsOf returns the workspace's taskless events of exactly kind.
func workspaceEventsOf(t *testing.T, x Fixture, workspace, kind string) []core.Event {
	t.Helper()
	if x.WorkspaceEvents == nil {
		t.Fatal("fixture does not expose workspace events")
	}
	events, err := x.WorkspaceEvents(store.WithWorkspace(x.Context, workspace), kind)
	requireOK(t, err)
	var out []core.Event
	for _, event := range events {
		if event.Kind == kind {
			out = append(out, event)
		}
	}
	return out
}

func eventPayload(t *testing.T, event core.Event) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("decode %s payload: %v", event.Kind, err)
	}
	return payload
}

func requirePayload(t *testing.T, event core.Event, want map[string]any) map[string]any {
	t.Helper()
	payload := eventPayload(t, event)
	for key, value := range want {
		if fmt.Sprint(payload[key]) != fmt.Sprint(value) {
			t.Fatalf("%s payload %s=%v want %v (payload=%v)", event.Kind, key, payload[key], value, payload)
		}
	}
	return payload
}

// newForeignWorkspace bootstraps a second workspace for ledger isolation and
// cross-workspace refusals.
func newForeignWorkspace(t *testing.T, x Fixture, suffix string) string {
	t.Helper()
	foreign := x.Workspace + "-" + suffix
	_, err := x.Backend.BootstrapWorkspaceConfig(store.WithWorkspace(x.Context, foreign), &config.Config{Workspace: foreign, Repos: x.Config.Repos})
	requireOK(t, err)
	return foreign
}

// runMembershipAuditEvents checks the granted event and both revoked forms
// with workspace, actor, and payload on every backend
// (req-accounts-and-membership AC-2.1, AC-3.1).
func runMembershipAuditEvents(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	st := x.Backend
	foreign := newForeignWorkspace(t, x, "audit")
	grantedBefore := len(workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted"))
	revokedBefore := len(workspaceEventsOf(t, x, x.Workspace, "workspace.membership_revoked"))
	foreignBefore := len(workspaceEventsOf(t, x, foreign, "workspace.membership_granted")) + len(workspaceEventsOf(t, x, foreign, "workspace.membership_revoked"))
	member, err := st.ProvisionIdentityUser(ctx, "audited@example.test", "Audited")
	requireOK(t, err)
	_, err = st.GrantWorkspaceRole(ctx, "Audited@Example.test", x.Workspace, core.WorkspaceRoleExecutor)
	requireOK(t, err)
	requireOK(t, st.RevokeWorkspaceRole(ctx, member.ID, x.Workspace))
	_, err = st.GrantWorkspaceRole(ctx, "audit-invitee@example.test", x.Workspace, core.WorkspaceRoleViewer)
	requireOK(t, err)
	requireOK(t, st.RevokeWorkspaceInvitation(ctx, "Audit-Invitee@example.test", x.Workspace))

	ownerActor := store.UserActorID(owner.ID)
	granted := workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted")[grantedBefore:]
	revoked := workspaceEventsOf(t, x, x.Workspace, "workspace.membership_revoked")[revokedBefore:]
	if len(granted) != 2 || len(revoked) != 2 {
		t.Fatalf("granted=%d revoked=%d, want 2 and 2", len(granted), len(revoked))
	}
	for _, event := range append(append([]core.Event{}, granted...), revoked...) {
		if event.ActorID != ownerActor || event.ActorRole != core.ActorUser {
			t.Fatalf("%s actor=%s/%s want %s/user", event.Kind, event.ActorID, event.ActorRole, ownerActor)
		}
	}
	requirePayload(t, granted[0], map[string]any{"workspace_id": x.Workspace, "email": "audited@example.test", "role": core.WorkspaceRoleExecutor, "invitation": false, "granted_by": owner.ID})
	requirePayload(t, granted[1], map[string]any{"workspace_id": x.Workspace, "email": "audit-invitee@example.test", "role": core.WorkspaceRoleViewer, "invitation": true, "granted_by": owner.ID})
	requirePayload(t, revoked[0], map[string]any{"workspace_id": x.Workspace, "user_id": member.ID})
	if _, ok := eventPayload(t, revoked[0])["invitation"]; ok {
		t.Fatalf("member revoke carries the invitation marker: %s", revoked[0].Payload)
	}
	requirePayload(t, revoked[1], map[string]any{"workspace_id": x.Workspace, "email": "audit-invitee@example.test", "invitation": true, "revoked_by": owner.ID})
	if after := len(workspaceEventsOf(t, x, foreign, "workspace.membership_granted")) + len(workspaceEventsOf(t, x, foreign, "workspace.membership_revoked")); after != foreignBefore {
		t.Fatalf("membership events leaked into another workspace: before=%d after=%d", foreignBefore, after)
	}
	// A grant that names another workspace is recorded in that workspace's
	// ledger, whatever workspace the call's context carries.
	_, err = st.GrantWorkspaceRole(ctx, "foreign-audit@example.test", foreign, core.WorkspaceRoleViewer)
	requireOK(t, err)
	foreignGranted := workspaceEventsOf(t, x, foreign, "workspace.membership_granted")
	if len(foreignGranted) == 0 {
		t.Fatal("foreign grant recorded no event in its workspace")
	}
	requirePayload(t, foreignGranted[len(foreignGranted)-1], map[string]any{"workspace_id": foreign, "email": "foreign-audit@example.test", "invitation": true})
	if got := len(workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted")) - grantedBefore; got != 2 {
		t.Fatalf("foreign grant leaked into the context workspace: granted=%d", got)
	}
}

// hostLinkCase issues links as the host command does: under its system actor,
// with no credential, and with the fixture workspace bound, so an event that
// follows the bound workspace shows in the wrong ledger.
type hostLinkCase struct {
	// grants acts as the operator and only gives invitations. reads carries the
	// host context, for every issuance and every read around it.
	grants, reads revocationCase
	actor         store.Actor
}

const hostLinkSeed = "hostlocal-seed@example.test"

// runHostLocalIssueLinkAdmission checks whom the host-local act admits and what
// it records: one resend in each workspace with a pending invitation, or the
// host as the source of the issue event when there is none.
func runHostLocalIssueLinkAdmission(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	if x.DeploymentEvents == nil || x.ReactivateUser == nil || x.RevocationSnapshot == nil || x.WorkspaceEvents == nil {
		t.Fatal("conformance fixture must provide DeploymentEvents, ReactivateUser, RevocationSnapshot, and WorkspaceEvents for the host link cases")
	}
	foreign := newForeignWorkspace(t, x, "hostlocal")
	_, err := x.Backend.GrantWorkspaceRole(ctx, owner.Email, foreign, core.WorkspaceRoleOperator)
	requireOK(t, err)
	actor := store.SystemActor("conveyor-cli")
	host := store.WithActor(x.Context, actor)
	if _, ok := store.CredentialFromContext(host); ok {
		t.Fatal("the host context carries a user credential")
	}
	if bound, _ := store.WorkspaceFromContext(host); bound != x.Workspace {
		t.Fatalf("the host context is bound to %q, want %s", bound, x.Workspace)
	}
	c := hostLinkCase{
		grants: revocationCase{x: x, st: x.Backend, ctx: ctx, owner: owner, second: foreign},
		reads:  revocationCase{x: x, st: x.Backend, ctx: host, owner: owner, second: foreign},
		actor:  actor,
	}
	c.invite(t, hostLinkSeed, x.Workspace, foreign)
	_, err = x.Backend.IssueSignInLink(host, hostLinkSeed)
	requireOK(t, err)

	for _, test := range []struct {
		name string
		run  func(*testing.T, hostLinkCase)
	}{
		{"HostAuditTwo", hostAuditTwo},
		{"HostAuditOne", hostAuditOne},
		{"HostAuditActive", hostAuditActive},
		{"HostAuditUnknown", hostAuditUnknown},
		{"HostAuditRollback", hostAuditRollback},
		// The last case archives the second workspace.
		{"HostAuditArchived", hostAuditArchived},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, c) })
	}
}

func (c hostLinkCase) invite(t *testing.T, email string, workspaces ...string) {
	t.Helper()
	for _, workspace := range workspaces {
		c.grants.grant(t, email, workspace, core.WorkspaceRoleViewer)
	}
}

// ledgers returns every taskless event of both workspaces, whatever its kind.
// The in-memory store lists its deployment events beside them, so an event that
// the deployment ledger holds is left out, and only that one.
func (c hostLinkCase) ledgers(t *testing.T) map[string][]core.Event {
	t.Helper()
	deployment := map[int64]core.Event{}
	for _, event := range c.reads.x.DeploymentEvents(t, c.reads.ctx, "") {
		deployment[event.ID] = event
	}
	out := map[string][]core.Event{}
	for _, workspace := range []string{c.reads.x.Workspace, c.reads.second} {
		events, err := c.reads.x.WorkspaceEvents(store.WithWorkspace(c.reads.ctx, workspace), "")
		requireOK(t, err)
		out[workspace] = slices.DeleteFunc(events, func(event core.Event) bool {
			held, ok := deployment[event.ID]
			return ok && reflect.DeepEqual(held, event)
		})
	}
	return out
}

// seen proves that the reads of a case see what a host link records: both
// grants, both resends, the live link and the issue event of the seed.
func (c hostLinkCase) seen(t *testing.T) {
	t.Helper()
	for workspace, events := range c.ledgers(t) {
		for _, kind := range []string{"workspace.membership_granted", "workspace.invitation_resent"} {
			if got := len(eventsNaming(t, events, kind, "email", hostLinkSeed)); got != 1 {
				t.Fatalf("the ledger of %s shows %d %s events of the seed, want 1", workspace, got, kind)
			}
		}
	}
	state := c.reads.state(t, hostLinkSeed)
	links := state.table(RevocationLinks)
	if len(links) != 1 || !links[0].RedeemedAt.IsZero() {
		t.Fatalf("the reads show %d links of the seed, want one unused", len(links))
	}
	if got := len(eventsNaming(t, state.deployment, "identity.signin_link_issued", "signin_link_id", links[0].ID)); got != 1 {
		t.Fatalf("the deployment ledger shows %d issue events of the seed, want 1", got)
	}
}

// attempt issues a host link and returns the steps that the store reached. The
// step numbered failAt among the resends fails with broken, and zero fails none.
func (c hostLinkCase) attempt(typed string, failAt int, broken error) ([]string, core.IssuedSignInLink, error) {
	var steps []string
	resends := 0
	ctx := store.WithIdentityTestHook(c.reads.ctx, func(stage string) error {
		steps = append(steps, stage)
		if stage == store.IdentityHookInvitationResentAudit {
			if resends++; resends == failAt {
				return broken
			}
		}
		return nil
	})
	link, err := c.reads.st.IssueSignInLink(ctx, typed)
	return steps, link, err
}

func hostLinkSteps(resends int) []string {
	return append([]string{store.IdentityHookSignInLinkStored}, slices.Repeat([]string{store.IdentityHookInvitationResentAudit}, resends)...)
}

// issue issues one host link for an address with a pending invitation in
// exactly the workspaces invitedTo, and proves everything that the act recorded
// in both workspaces and in the deployment ledger. It returns the link and its
// stored row.
func (c hostLinkCase) issue(t *testing.T, typed string, invitedTo ...string) (core.IssuedSignInLink, RevocationRow) {
	t.Helper()
	email := strings.ToLower(typed)
	before, ledgers := c.reads.state(t, email), c.ledgers(t)
	pending := before.roles(RevocationInvitations)
	if len(pending) != len(invitedTo) {
		t.Fatalf("%s has pending invitations %v, want them in %v", email, pending, invitedTo)
	}
	for _, workspace := range invitedTo {
		if _, ok := pending[workspace]; !ok || len(eventsNaming(t, ledgers[workspace], "workspace.membership_granted", "email", email)) != 1 {
			t.Fatalf("%s has no pending invitation with its grant event in %s", email, workspace)
		}
	}

	steps, link, err := c.attempt(typed, 0, nil)
	requireOK(t, err)
	after := c.ledgers(t)
	added, counts := map[string][]core.Event{}, map[string]int{}
	for workspace := range ledgers {
		added[workspace] = requireAppended(t, "host link ledger of "+workspace, ledgers[workspace], after[workspace])
		counts[workspace] = len(added[workspace])
	}
	if want := hostLinkSteps(len(invitedTo)); !slices.Equal(steps, want) {
		t.Fatalf("the host link ran the steps %v and recorded the events %v, want %v", steps, counts, want)
	}
	for workspace, events := range added {
		want := 0
		if slices.Contains(invitedTo, workspace) {
			want = 1
		}
		if len(events) != want {
			t.Fatalf("the host link recorded %v events, want %d in %s", counts, want, workspace)
		}
		for _, event := range events {
			if event.Kind != "workspace.invitation_resent" {
				t.Fatalf("the host link recorded %s in %s, want a resend", event.Kind, workspace)
			}
			if event.ActorID != c.actor.ID || event.ActorRole != core.ActorSystem {
				t.Fatalf("the resend's actor is %s with role %s, want %s with role system", event.ActorID, event.ActorRole, c.actor.ID)
			}
			// The exact map holds the invited workspace, the normalized address
			// and the system sender, and so leaves no room for a user.
			if payload, want := eventPayload(t, event), map[string]any{"workspace_id": workspace, "email": email, "resent_by": c.actor.ID}; !reflect.DeepEqual(payload, want) {
				t.Fatalf("the resend's payload is %v, want %v", payload, want)
			}
		}
	}

	row := c.reads.issued(t, email, link)
	issued := requireAppended(t, "host link deployment ledger", before.deployment, c.reads.state(t, email).deployment)
	if len(issued) != 1 || issued[0].Kind != "identity.signin_link_issued" {
		t.Fatalf("the host link recorded %d deployment events, want one issue event", len(issued))
	}
	if issued[0].ActorID != c.actor.ID || issued[0].ActorRole != core.ActorSystem {
		t.Fatalf("the issue event's actor is %s with role %s, want %s with role system", issued[0].ActorID, issued[0].ActorRole, c.actor.ID)
	}
	want := map[string]any{"signin_link_id": row.ID, "email": email}
	if len(invitedTo) == 0 {
		want["source"] = "host"
	}
	if payload := eventPayload(t, issued[0]); !reflect.DeepEqual(payload, want) {
		t.Fatalf("the issue event's payload is %v, want %v", payload, want)
	}
	return link, row
}

func hostAuditTwo(t *testing.T, c hostLinkCase) {
	const email = "hostlocal-two@example.test"
	c.invite(t, email, c.reads.x.Workspace, c.reads.second)
	c.issue(t, email, c.reads.x.Workspace, c.reads.second)
}

// hostAuditOne invites an address only to the workspace that is not bound. The
// bound workspace's whole ledger stays as it was, so the address never reaches
// a workspace that did not invite it.
func hostAuditOne(t *testing.T, c hostLinkCase) {
	c.invite(t, "hostlocal-invitee@example.test", c.reads.second)
	c.issue(t, "HostLocal-Invitee@example.test", c.reads.second)

	// The same holds for an active account that keeps a pending invitation.
	const email = "hostlocal-named@example.test"
	owner := userContext(c.reads.x.Context, c.reads.owner.ID)
	user, err := c.reads.st.ProvisionIdentityUser(owner, email, "Named")
	requireOK(t, err)
	deactivateUser(t, c.reads.x, owner, user.ID)
	c.invite(t, email, c.reads.second)
	c.reads.x.ReactivateUser(t, owner, user.ID)
	if users := c.reads.state(t, email).table(RevocationUsers); len(users) != 1 || users[0].ID != user.ID || users[0].Value != "active" {
		t.Fatalf("%s has %d accounts, want the one active account %s", email, len(users), user.ID)
	}
	if _, row := c.issue(t, email, c.reads.second); row.UserID != user.ID {
		t.Fatalf("the link names account %q, want %s", row.UserID, user.ID)
	}
	c.seen(t)
}

func hostAuditActive(t *testing.T, c hostLinkCase) {
	c.seen(t)
	if _, row := c.issue(t, c.reads.owner.Email); row.UserID != c.reads.owner.ID {
		t.Fatalf("the link names account %q, want the owner %s", row.UserID, c.reads.owner.ID)
	}
}

func hostAuditUnknown(t *testing.T, c hostLinkCase) {
	const email = "hostlocal-unknown@example.test"
	c.seen(t)
	c.issue(t, c.reads.owner.Email)
	before, ledgers := c.reads.state(t, email), c.ledgers(t)
	_, link, err := c.attempt(email, 0, nil)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a host link for an unknown address answered %v, want not found", err)
	}
	if link != (core.IssuedSignInLink{}) {
		t.Fatalf("the refusal answered an email=%v and a link=%v", link.Email != "", link.Value != "")
	}
	c.requireSameLedgers(t, "a refused host link", ledgers)
	requireSameState(t, "a refused host link", before, c.reads.state(t, email))
}

func (c hostLinkCase) requireSameLedgers(t *testing.T, what string, before map[string][]core.Event) {
	t.Helper()
	after := c.ledgers(t)
	for workspace := range before {
		if added := requireAppended(t, what+" ledger of "+workspace, before[workspace], after[workspace]); len(added) != 0 {
			t.Fatalf("%s: %d events recorded in %s, first %s", what, len(added), workspace, added[0].Kind)
		}
	}
}

// hostAuditRollback fails the second workspace's resend. The first resend, the
// issue event, the new link and the end of the earlier link all go with it.
func hostAuditRollback(t *testing.T, c hostLinkCase) {
	const email = "hostlocal-rollback@example.test"
	workspaces := []string{c.reads.x.Workspace, c.reads.second}
	c.seen(t)
	c.invite(t, email, workspaces...)
	earlier, row := c.issue(t, email, workspaces...)
	before, ledgers := c.reads.state(t, email), c.ledgers(t)

	broken := errors.New("the second resend cannot be recorded")
	steps, link, err := c.attempt(email, 2, broken)
	if want := hostLinkSteps(2); !slices.Equal(steps, want) {
		t.Fatalf("the failed host link ran the steps %v, want %v", steps, want)
	}
	if !errors.Is(err, broken) || link != (core.IssuedSignInLink{}) {
		t.Fatalf("the failed host link answered error=%v and a link=%v, want the failure alone", err, link.Value != "")
	}
	c.requireSameLedgers(t, "a failed host link", ledgers)
	after := c.reads.state(t, email)
	if added := requireAppended(t, "a failed host link deployment ledger", before.deployment, after.deployment); len(added) != 0 {
		t.Fatalf("a failed host link recorded %d deployment events, first %s", len(added), added[0].Kind)
	}
	requireSameRows(t, "a failed host link", before.rows, after.rows)
	c.reads.redeemed(t, email, earlier, row, map[string]core.WorkspaceRole{workspaces[0]: core.WorkspaceRoleViewer, workspaces[1]: core.WorkspaceRoleViewer})
}

// hostAuditArchived proves that an archived workspace records the resend too,
// because the link still turns its invitation into a role, and that the act
// does not bring the workspace back.
func hostAuditArchived(t *testing.T, c hostLinkCase) {
	const email = "hostlocal-archived@example.test"
	owner := userContext(c.reads.x.Context, c.reads.owner.ID)
	opens := func(want bool) {
		t.Helper()
		if got, err := c.reads.st.AuthorizeWorkspace(owner, c.reads.owner.ID, c.reads.second, core.CapabilityViewWorkspace); err != nil || got != want {
			t.Fatalf("the operator opens %s=%v err=%v, want %v", c.reads.second, got, err, want)
		}
	}
	c.invite(t, email, c.reads.x.Workspace, c.reads.second)
	opens(true)
	archived, err := c.reads.st.ArchiveWorkspace(owner, c.reads.second, c.reads.second)
	requireOK(t, err)
	if !archived.Archived || !archived.Changed {
		t.Fatalf("archive of %s = %+v", c.reads.second, archived)
	}
	c.issue(t, email, c.reads.x.Workspace, c.reads.second)
	opens(false)
}

// runScopedResend checks that IssueInvitationSignInLink issues only for a
// pending invitation in the named workspace, records one resend event per
// successful resend, and rotates or records nothing on refusal.
func runScopedResend(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	st := x.Backend
	foreign := newForeignWorkspace(t, x, "scoped")
	c := revocationCase{x: x, st: st, ctx: ctx, owner: owner, second: foreign}
	// issued proves that one issuance by the operator recorded one issue event,
	// which names the stored link and the address and nothing else.
	issued := func(what string, before []core.Event, link core.IssuedSignInLink) {
		t.Helper()
		row := c.issued(t, "scoped@example.test", link)
		added := requireAppended(t, what, before, x.DeploymentEvents(t, ctx, ""))
		if len(added) != 1 || added[0].Kind != "identity.signin_link_issued" || added[0].ActorID != store.UserActorID(owner.ID) || added[0].ActorRole != core.ActorUser {
			t.Fatalf("%s recorded the deployment events %+v, want one issue event by the operator", what, added)
		}
		if payload, want := eventPayload(t, added[0]), map[string]any{"signin_link_id": row.ID, "email": "scoped@example.test"}; !reflect.DeepEqual(payload, want) {
			t.Fatalf("%s: the issue event's payload is %v, want %v", what, payload, want)
		}
	}
	resentBefore := len(workspaceEventsOf(t, x, x.Workspace, "workspace.invitation_resent"))
	_, err := st.GrantWorkspaceRole(ctx, "scoped@example.test", x.Workspace, core.WorkspaceRoleViewer)
	requireOK(t, err)
	deployment := x.DeploymentEvents(t, ctx, "")
	initial, err := st.IssueInvitationSignInLink(ctx, x.Workspace, "scoped@example.test", store.SignInLinkInvitation)
	requireOK(t, err)
	issued("the first invitation", deployment, initial)
	if got := len(workspaceEventsOf(t, x, x.Workspace, "workspace.invitation_resent")); got != resentBefore {
		t.Fatalf("initial invitation issuance recorded a resend: %d", got-resentBefore)
	}
	deployment = x.DeploymentEvents(t, ctx, "")
	resent, err := st.IssueInvitationSignInLink(ctx, x.Workspace, "Scoped@Example.TEST", store.SignInLinkResend)
	requireOK(t, err)
	if resent.Email != "scoped@example.test" || resent.Value == "" || resent.Value == initial.Value {
		t.Fatalf("resent link=%+v", resent)
	}
	issued("the operator's resend", deployment, resent)
	events := workspaceEventsOf(t, x, x.Workspace, "workspace.invitation_resent")[resentBefore:]
	if len(events) != 1 || events[0].ActorID != store.UserActorID(owner.ID) || events[0].ActorRole != core.ActorUser {
		t.Fatalf("resend events=%+v", events)
	}
	payload := requirePayload(t, events[0], map[string]any{"workspace_id": x.Workspace, "email": "scoped@example.test", "resent_by": owner.ID})
	if len(payload) != 3 {
		t.Fatalf("resend payload carries extra fields: %v", payload)
	}
	if strings.Contains(string(events[0].Payload), "cv_signin_") {
		t.Fatalf("resend payload carries a link value: %s", events[0].Payload)
	}

	_, err = st.GrantWorkspaceRole(ctx, "scoped-revoked@example.test", x.Workspace, core.WorkspaceRoleViewer)
	requireOK(t, err)
	requireOK(t, st.RevokeWorkspaceInvitation(ctx, "scoped-revoked@example.test", x.Workspace))
	for _, refused := range []struct{ name, workspace, email string }{
		{"wrong workspace", foreign, "scoped@example.test"},
		{"unknown email", x.Workspace, "scoped-unknown@example.test"},
		{"existing account", x.Workspace, owner.Email},
		{"revoked invitation", x.Workspace, "scoped-revoked@example.test"},
		{"malformed email", x.Workspace, "not an address"},
	} {
		for _, purpose := range []store.SignInLinkPurpose{store.SignInLinkResend, store.SignInLinkInvitation} {
			if _, err := st.IssueInvitationSignInLink(ctx, refused.workspace, refused.email, purpose); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s %s error=%v, want not found", refused.name, purpose, err)
			}
		}
	}
	if got := len(workspaceEventsOf(t, x, x.Workspace, "workspace.invitation_resent")) - resentBefore; got != 1 {
		t.Fatalf("refusals appended resend events: %d", got-1)
	}
	// The foreign ledger shows a grant of its own, so its missing resend is not
	// a read that sees nothing.
	c.grant(t, "scoped-unrelated@example.test", foreign, core.WorkspaceRoleViewer)
	if got := len(eventsNaming(t, workspaceEventsOf(t, x, foreign, "workspace.membership_granted"), "workspace.membership_granted", "email", "scoped-unrelated@example.test")); got != 1 {
		t.Fatalf("the foreign ledger shows %d grants of its own invitation, want 1", got)
	}
	if got := len(workspaceEventsOf(t, x, foreign, "workspace.invitation_resent")); got != 0 {
		t.Fatalf("foreign workspace resend events=%d", got)
	}
	if _, err := st.IssueInvitationSignInLink(ctx, x.Workspace, "scoped@example.test", "operator-chosen"); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown purpose error=%v", err)
	}
	// The refused foreign resend rotated nothing: the earlier link still
	// redeems, and the rotated initial link does not.
	if _, _, err := st.RedeemSignInLink(ctx, initial.Value); err == nil {
		t.Fatal("link rotated by the resend still redeems")
	}
	_, user, err := st.RedeemSignInLink(ctx, resent.Value)
	requireOK(t, err)
	if user.Email != "scoped@example.test" {
		t.Fatalf("redeemed user=%+v", user)
	}
	if _, err := st.IssueInvitationSignInLink(ctx, x.Workspace, "scoped@example.test", store.SignInLinkResend); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resend after redemption error=%v", err)
	}
	if got := len(workspaceEventsOf(t, x, x.Workspace, "workspace.invitation_resent")) - resentBefore; got != 1 {
		t.Fatalf("resend events after consumption=%d", got)
	}
}

// revocationCase reads the stored rows and both ledgers around each act of the
// revoked-link cases, so a case proves what an act changed and what it left.
type revocationCase struct {
	x      Fixture
	st     store.Backend
	ctx    context.Context
	owner  core.IdentityUser
	second string
}

// revocationState is everything a revocation or a redemption of one email can
// change: the email's rows, the deployment ledger, and the membership ledger of
// both workspaces.
type revocationState struct {
	rows       []RevocationRow
	deployment []core.Event
	workspace  map[string][]core.Event
}

func (c revocationCase) state(t *testing.T, email string) revocationState {
	t.Helper()
	state := revocationState{
		rows:       c.x.RevocationSnapshot(t, c.ctx, email),
		deployment: c.x.DeploymentEvents(t, c.ctx, ""),
		workspace:  map[string][]core.Event{},
	}
	for _, workspace := range []string{c.x.Workspace, c.second} {
		events, err := c.x.WorkspaceEvents(store.WithWorkspace(c.x.Context, workspace), "workspace.")
		requireOK(t, err)
		state.workspace[workspace] = events
	}
	return state
}

func (s revocationState) table(name string) []RevocationRow {
	var out []RevocationRow
	for _, row := range s.rows {
		if row.Table == name {
			out = append(out, row)
		}
	}
	return out
}

func (s revocationState) roles(table string) map[string]core.WorkspaceRole {
	out := map[string]core.WorkspaceRole{}
	for _, row := range s.table(table) {
		out[row.ID] = core.WorkspaceRole(row.Value)
	}
	return out
}

// requireSameRows names the table and keys of rows that differ and never
// prints a stored column, because a row holds digests.
func requireSameRows(t *testing.T, what string, before, after []RevocationRow) {
	t.Helper()
	if slices.Equal(before, after) {
		return
	}
	var changed []string
	for _, row := range before {
		if !slices.Contains(after, row) {
			changed = append(changed, "before "+row.Table+" "+row.ID)
		}
	}
	for _, row := range after {
		if !slices.Contains(before, row) {
			changed = append(changed, "after "+row.Table+" "+row.ID)
		}
	}
	t.Fatalf("%s: stored rows differ: %v", what, changed)
}

// requireAppended returns the events after holds beyond before, and fails when
// an earlier event is missing or changed.
func requireAppended(t *testing.T, what string, before, after []core.Event) []core.Event {
	t.Helper()
	earlier := map[int64]core.Event{}
	for _, event := range before {
		earlier[event.ID] = event
	}
	var added []core.Event
	for _, event := range after {
		known, ok := earlier[event.ID]
		if !ok {
			added = append(added, event)
			continue
		}
		if !reflect.DeepEqual(known, event) {
			t.Fatalf("%s: recorded event %d changed", what, event.ID)
		}
		delete(earlier, event.ID)
	}
	if len(earlier) != 0 {
		t.Fatalf("%s: %d recorded events disappeared", what, len(earlier))
	}
	return added
}

func requireSameState(t *testing.T, what string, before, after revocationState) {
	t.Helper()
	requireSameRows(t, what, before.rows, after.rows)
	if added := requireAppended(t, what+" deployment ledger", before.deployment, after.deployment); len(added) != 0 {
		t.Fatalf("%s: %d deployment events recorded, first %s", what, len(added), added[0].Kind)
	}
	for workspace := range before.workspace {
		if added := requireAppended(t, what+" ledger of "+workspace, before.workspace[workspace], after.workspace[workspace]); len(added) != 0 {
			t.Fatalf("%s: %d events recorded in %s, first %s", what, len(added), workspace, added[0].Kind)
		}
	}
}

func eventsNaming(t *testing.T, events []core.Event, kind, key, value string) []core.Event {
	t.Helper()
	var out []core.Event
	for _, event := range events {
		if event.Kind == kind && eventPayload(t, event)[key] == value {
			out = append(out, event)
		}
	}
	return out
}

func (c revocationCase) grant(t *testing.T, email, workspace string, role core.WorkspaceRole) {
	t.Helper()
	granted, err := c.st.GrantWorkspaceRole(c.ctx, email, workspace, role)
	requireOK(t, err)
	if !granted.Invitation || !c.pending(t, email, workspace) {
		t.Fatalf("grant to %s in %s left no pending invitation", email, workspace)
	}
}

func (c revocationCase) pending(t *testing.T, email, workspace string) bool {
	t.Helper()
	invitations, err := c.st.ListWorkspaceInvitations(c.ctx, workspace)
	requireOK(t, err)
	return slices.ContainsFunc(invitations, func(item core.WorkspaceInvitation) bool { return item.Email == email })
}

// issued proves that the link just returned is the email's one unused stored
// link, that it has not expired, and that the ledger names every stored link of
// the email exactly once. It returns the stored row.
func (c revocationCase) issued(t *testing.T, email string, link core.IssuedSignInLink) RevocationRow {
	t.Helper()
	state := c.state(t, email)
	var live []RevocationRow
	for _, row := range state.table(RevocationLinks) {
		if row.RedeemedAt.IsZero() {
			live = append(live, row)
		}
		if got := len(eventsNaming(t, state.deployment, "identity.signin_link_issued", "signin_link_id", row.ID)); got != 1 {
			t.Fatalf("link %s has %d issued events, want 1", row.ID, got)
		}
	}
	if named := eventsNaming(t, state.deployment, "identity.signin_link_issued", "email", email); len(named) != len(state.table(RevocationLinks)) {
		t.Fatalf("%d issued events name %s, want one for each of %d links", len(named), email, len(state.table(RevocationLinks)))
	}
	if link.Email != email || link.Value == "" || len(live) != 1 || !live[0].ExpiresAt.After(time.Now()) {
		t.Fatalf("issued link for %q has a value=%v and %d unused stored rows, want one that has not expired", link.Email, link.Value != "", len(live))
	}
	return live[0]
}

// revoke revokes the email's invitation in workspace through a padded,
// mixed-case address, and returns a check of what the revocation stored. A case
// tries the old link first and runs the check after it: the check reads the
// state from before that attempt. It proves that the invitation is the only one
// removed, that every unused link of the email ended and nothing else in a link
// moved, and that exactly one revocation event was recorded.
func (c revocationCase) revoke(t *testing.T, email, workspace string) func(*testing.T) {
	t.Helper()
	before := c.state(t, email)
	name, _, _ := strings.Cut(email, "@")
	requireOK(t, c.st.RevokeWorkspaceInvitation(c.ctx, "  "+strings.ToUpper(name)+"@Example.TEST ", workspace))
	after := c.state(t, email)
	return func(t *testing.T) {
		t.Helper()
		c.requireRevoked(t, email, workspace, before, after)
	}
}

func (c revocationCase) requireRevoked(t *testing.T, email, workspace string, before, after revocationState) {
	t.Helper()
	for _, table := range []string{RevocationUsers, RevocationSessions, RevocationBindings} {
		requireSameRows(t, "revocation", before.table(table), after.table(table))
	}
	kept := slices.DeleteFunc(before.table(RevocationInvitations), func(row RevocationRow) bool { return row.ID == workspace })
	requireSameRows(t, "revocation in "+workspace, kept, after.table(RevocationInvitations))
	if len(kept) != len(before.table(RevocationInvitations))-1 || c.pending(t, email, workspace) {
		t.Fatalf("invitation for %s in %s was not the one removed", email, workspace)
	}
	links, ended := before.table(RevocationLinks), after.table(RevocationLinks)
	if len(links) != len(ended) {
		t.Fatalf("revocation left %d stored links of %d", len(ended), len(links))
	}
	for i, link := range links {
		if !link.RedeemedAt.IsZero() {
			requireSameRows(t, "revocation of a used link", links[i:i+1], ended[i:i+1])
			continue
		}
		if ended[i].RedeemedAt.IsZero() {
			t.Fatalf("link %s is still unused after the revocation", link.ID)
		}
		if ended[i].ID != link.ID || ended[i].UserID != link.UserID || !ended[i].ExpiresAt.Equal(link.ExpiresAt) {
			t.Fatalf("revocation changed more than the use time of link %s", link.ID)
		}
	}

	if added := requireAppended(t, "revocation deployment ledger", before.deployment, after.deployment); len(added) != 0 {
		t.Fatalf("revocation recorded %d deployment events, first %s", len(added), added[0].Kind)
	}
	for scope := range before.workspace {
		added := requireAppended(t, "revocation ledger of "+scope, before.workspace[scope], after.workspace[scope])
		if scope != workspace {
			if len(added) != 0 {
				t.Fatalf("revocation recorded %d events in %s", len(added), scope)
			}
			continue
		}
		if len(added) != 1 || added[0].Kind != "workspace.membership_revoked" || added[0].ActorID != store.UserActorID(c.owner.ID) || added[0].ActorRole != core.ActorUser {
			t.Fatalf("revocation events=%+v, want one revocation by the operator", added)
		}
		if payload := requirePayload(t, added[0], map[string]any{"workspace_id": workspace, "email": email, "invitation": true, "revoked_by": c.owner.ID}); len(payload) != 4 {
			t.Fatalf("revocation payload=%v, want its four fields", payload)
		}
	}
}

// refused proves that link opens nothing: the answer of a used link, empty
// results, and no change to any row or ledger.
func (c revocationCase) refused(t *testing.T, email string, link core.IssuedSignInLink, row RevocationRow) revocationState {
	t.Helper()
	before := c.state(t, email)
	session, user, err := c.st.RedeemSignInLink(c.ctx, link.Value)
	if !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("revoked link %s still redeems or fails otherwise: error=%v, want the invalid credential error", row.ID, err)
	}
	if session != (core.DashboardSession{}) || user != (core.IdentityUser{}) {
		t.Fatalf("refused redemption of link %s returned session %q for account %q", row.ID, session.ID, user.ID)
	}
	after := c.state(t, email)
	requireSameState(t, "refused redemption", before, after)
	if got := len(eventsNaming(t, after.deployment, "identity.signin_link_redeemed", "signin_link_id", row.ID)); got != 0 {
		t.Fatalf("refused link %s has %d redemption events", row.ID, got)
	}
	return after
}

// redeemed proves that link works: one active account, one new session that
// verifies, the wanted bindings, one redemption grant for each consumed
// invitation, and one event each for the redemption and the session.
func (c revocationCase) redeemed(t *testing.T, email string, link core.IssuedSignInLink, row RevocationRow, bindings map[string]core.WorkspaceRole) {
	t.Helper()
	before := c.state(t, email)
	session, user, err := c.st.RedeemSignInLink(c.ctx, link.Value)
	requireOK(t, err)
	after := c.state(t, email)

	users := after.table(RevocationUsers)
	if len(users) != 1 || users[0].ID != user.ID || users[0].Value != "active" || user.Email != email {
		t.Fatalf("redemption for %s left %d accounts and returned account %q", email, len(users), user.ID)
	}
	var opened []RevocationRow
	for _, stored := range after.table(RevocationSessions) {
		if !slices.Contains(before.table(RevocationSessions), stored) {
			opened = append(opened, stored)
		}
	}
	if len(opened) != 1 || opened[0].ID != session.ID || opened[0].UserID != user.ID {
		t.Fatalf("redemption for %s stored %d new sessions, want the returned one", email, len(opened))
	}
	auth, err := c.st.VerifyDashboardSession(c.ctx, session.Value)
	requireOK(t, err)
	if auth.OwnerUserID != user.ID {
		t.Fatalf("session owner=%s want %s", auth.OwnerUserID, user.ID)
	}
	if got := after.roles(RevocationBindings); !maps.Equal(got, bindings) {
		t.Fatalf("bindings after the redemption=%v want %v", got, bindings)
	}
	if left := after.roles(RevocationInvitations); len(left) != 0 {
		t.Fatalf("invitations after the redemption=%v want none", left)
	}
	for _, stored := range after.table(RevocationLinks) {
		if stored.ID == row.ID && (stored.RedeemedAt.IsZero() || stored.UserID != user.ID) {
			t.Fatalf("redeemed link %s is unused=%v and names account %q", row.ID, stored.RedeemedAt.IsZero(), stored.UserID)
		}
	}

	actor := store.UserActorID(user.ID)
	invited := before.roles(RevocationInvitations)
	for scope := range before.workspace {
		added := requireAppended(t, "redemption ledger of "+scope, before.workspace[scope], after.workspace[scope])
		role, consumed := invited[scope]
		if !consumed {
			if len(added) != 0 {
				t.Fatalf("redemption recorded %d events in %s, which held no invitation", len(added), scope)
			}
			continue
		}
		if len(added) != 1 || added[0].Kind != "workspace.membership_granted" || added[0].ActorID != actor {
			t.Fatalf("redemption events in %s=%+v, want one grant by the account", scope, added)
		}
		requirePayload(t, added[0], map[string]any{"workspace_id": scope, "user_id": user.ID, "email": email, "role": role, "redemption": true})
	}
	added := requireAppended(t, "redemption deployment ledger", before.deployment, after.deployment)
	if len(added) != 2 || len(eventsNaming(t, added, "identity.signin_link_redeemed", "signin_link_id", row.ID)) != 1 ||
		len(eventsNaming(t, added, "identity.dashboard_session_created", "session_id", session.ID)) != 1 ||
		added[0].ActorID != actor || added[1].ActorID != actor {
		t.Fatalf("redemption recorded %d deployment events, want one redemption and one session by the account", len(added))
	}
}

// usedUp proves that a second use of a redeemed link is refused and changes no
// row and no ledger.
func (c revocationCase) usedUp(t *testing.T, email string, link core.IssuedSignInLink) {
	t.Helper()
	before := c.state(t, email)
	session, user, err := c.st.RedeemSignInLink(c.ctx, link.Value)
	if !errors.Is(err, core.ErrInvalidCredential) || session != (core.DashboardSession{}) || user != (core.IdentityUser{}) {
		t.Fatalf("second use answered session %q for account %q: error=%v, want the invalid credential error", session.ID, user.ID, err)
	}
	requireSameState(t, "second use of a link", before, c.state(t, email))
}

// fresh redeems a new address through the same reads, so a case that proves a
// refusal also proves that those reads see an account, a session and a role.
func (c revocationCase) fresh(t *testing.T, email string) {
	t.Helper()
	c.grant(t, email, c.x.Workspace, core.WorkspaceRoleViewer)
	link, err := c.st.IssueInvitationSignInLink(c.ctx, c.x.Workspace, email, store.SignInLinkInvitation)
	requireOK(t, err)
	c.redeemed(t, email, link, c.issued(t, email, link), map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleViewer})
}

// runRevokedInvitationLinks checks that revoking an invitation ends every
// unused sign-in link of its email, whoever issued the link and whatever
// account it names, and that it leaves other invitations and other addresses
// alone. Each case uses its own address.
func runRevokedInvitationLinks(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	if x.DeploymentEvents == nil || x.ReactivateUser == nil || x.RevocationSnapshot == nil || x.WorkspaceEvents == nil {
		t.Fatal("conformance fixture must provide DeploymentEvents, ReactivateUser, RevocationSnapshot, and WorkspaceEvents for the revoked link cases")
	}
	c := revocationCase{x: x, st: x.Backend, ctx: ctx, owner: owner, second: newForeignWorkspace(t, x, "revoked-links")}
	first := x.Workspace
	for _, test := range []struct {
		name, email string
		// twin redeems a separate new address after the case.
		twin bool
		run  func(t *testing.T, email string)
	}{
		{"New", "revoked-new@example.test", true, func(t *testing.T, email string) {
			c.grant(t, email, first, core.WorkspaceRoleViewer)
			link, err := c.st.IssueInvitationSignInLink(ctx, first, email, store.SignInLinkInvitation)
			requireOK(t, err)
			row := c.issued(t, email, link)
			requireRevoked := c.revoke(t, email, first)
			after := c.refused(t, email, link, row)
			requireRevoked(t)
			if users, sessions, bindings := after.table(RevocationUsers), after.table(RevocationSessions), after.table(RevocationBindings); len(users)+len(sessions)+len(bindings) != 0 {
				t.Fatalf("revoked link left accounts=%d sessions=%d bindings=%d", len(users), len(sessions), len(bindings))
			}
		}},
		{"Missing", "revoked-missing@example.test", true, func(t *testing.T, email string) {
			c.grant(t, email, c.second, core.WorkspaceRoleContributor)
			link, err := c.st.IssueInvitationSignInLink(ctx, c.second, email, store.SignInLinkInvitation)
			requireOK(t, err)
			row := c.issued(t, email, link)
			before := c.state(t, email)
			if err := c.st.RevokeWorkspaceInvitation(ctx, email, first); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("revocation of an absent invitation error=%v, want not found", err)
			}
			requireSameState(t, "refused revocation", before, c.state(t, email))
			c.redeemed(t, email, link, row, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleContributor})
		}},
		{"Two", "revoked-two@example.test", true, func(t *testing.T, email string) {
			c.grant(t, email, first, core.WorkspaceRoleViewer)
			c.grant(t, email, c.second, core.WorkspaceRoleExecutor)
			old, err := c.st.IssueInvitationSignInLink(ctx, first, email, store.SignInLinkInvitation)
			requireOK(t, err)
			row := c.issued(t, email, old)
			requireRevoked := c.revoke(t, email, first)
			after := c.refused(t, email, old, row)
			requireRevoked(t)
			if got := after.roles(RevocationInvitations); !maps.Equal(got, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleExecutor}) || !c.pending(t, email, c.second) {
				t.Fatalf("pending invitations after the revocation=%v, want only the other workspace's", got)
			}
			if got := len(after.table(RevocationUsers)) + len(after.table(RevocationBindings)); got != 0 {
				t.Fatalf("revoked link left %d account and role rows", got)
			}
			fresh, err := c.st.IssueInvitationSignInLink(ctx, c.second, email, store.SignInLinkResend)
			requireOK(t, err)
			freshRow := c.issued(t, email, fresh)
			if fresh.Value == old.Value || freshRow.ID == row.ID {
				t.Fatalf("resend returned the ended link %s", row.ID)
			}
			c.refused(t, email, old, row)
			c.redeemed(t, email, fresh, freshRow, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleExecutor})
		}},
		{"Named", "revoked-named@example.test", true, func(t *testing.T, email string) {
			user, err := c.st.ProvisionIdentityUser(ctx, email, "Named")
			requireOK(t, err)
			deactivateUser(t, x, ctx, user.ID)
			c.grant(t, email, first, core.WorkspaceRoleViewer)
			x.ReactivateUser(t, ctx, user.ID)
			link, err := c.st.IssueInvitationSignInLink(ctx, first, email, store.SignInLinkResend)
			requireOK(t, err)
			row := c.issued(t, email, link)
			users := c.state(t, email).table(RevocationUsers)
			if len(users) != 1 || users[0].ID != user.ID || users[0].Value != "active" || row.UserID != user.ID {
				t.Fatalf("resent link names account %q, want the reactivated account %s of %d", row.UserID, user.ID, len(users))
			}
			requireRevoked := c.revoke(t, email, first)
			after := c.refused(t, email, link, row)
			requireRevoked(t)
			if sessions, bindings := after.table(RevocationSessions), after.table(RevocationBindings); len(sessions)+len(bindings) != 0 {
				t.Fatalf("revoked link opened sessions=%d bindings=%d for the named account", len(sessions), len(bindings))
			}
		}},
		{"HostSame", "revoked-host@example.test", true, func(t *testing.T, email string) {
			c.grant(t, email, first, core.WorkspaceRoleViewer)
			link, err := c.st.IssueSignInLink(systemContext(x.Context), email)
			requireOK(t, err)
			row := c.issued(t, email, link)
			issued := eventsNaming(t, c.state(t, email).deployment, "identity.signin_link_issued", "signin_link_id", row.ID)
			if len(issued) != 1 || issued[0].ActorRole != core.ActorSystem {
				t.Fatalf("host issuance events=%+v, want one by the system", issued)
			}
			requireRevoked := c.revoke(t, email, first)
			after := c.refused(t, email, link, row)
			requireRevoked(t)
			if got := len(after.table(RevocationUsers)) + len(after.table(RevocationSessions)) + len(after.table(RevocationBindings)); got != 0 {
				t.Fatalf("revoked host link left %d account, session and role rows", got)
			}
		}},
		{"Control", "revoked-other@example.test", false, func(t *testing.T, email string) {
			member := "revoked-control@example.test"
			memberWith(t, c.st, ctx, member, first, core.WorkspaceRoleViewer)
			link, err := c.st.IssueSignInLink(systemContext(x.Context), member)
			requireOK(t, err)
			row := c.issued(t, member, link)
			c.grant(t, email, first, core.WorkspaceRoleViewer)
			before := c.state(t, member)
			requireRevoked := c.revoke(t, email, first)
			requireSameRows(t, "another address after the revocation", before.rows, c.state(t, member).rows)
			requireRevoked(t)
			c.redeemed(t, member, link, row, map[string]core.WorkspaceRole{first: core.WorkspaceRoleViewer})
		}},
		{"Ledger", "revoked-ledger@example.test", false, func(t *testing.T, email string) {
			c.grant(t, email, first, core.WorkspaceRoleViewer)
			if len(workspaceEventsOf(t, x, first, "workspace.membership_granted")) == 0 {
				t.Fatal("the workspace ledger holds no grant to exclude")
			}
			for _, event := range x.DeploymentEvents(t, ctx, "") {
				if !strings.HasPrefix(event.Kind, "identity.") {
					t.Fatalf("the empty prefix returned %s, which is no deployment event", event.Kind)
				}
			}
			link, err := c.st.IssueInvitationSignInLink(ctx, first, email, store.SignInLinkInvitation)
			requireOK(t, err)
			row := c.issued(t, email, link)
			c.redeemed(t, email, link, row, map[string]core.WorkspaceRole{first: core.WorkspaceRoleViewer})
			all := x.DeploymentEvents(t, ctx, "")
			for i, event := range all {
				if i > 0 && (event.At.Before(all[i-1].At) || event.At.Equal(all[i-1].At) && event.ID <= all[i-1].ID) {
					t.Fatalf("deployment event %d is out of order after %d", event.ID, all[i-1].ID)
				}
			}
			issued, redeemed := "identity.signin_link_issued", "identity.signin_link_redeemed"
			for _, read := range []struct {
				prefix string
				kinds  []string
			}{
				{"", []string{issued, redeemed}},
				{issued, []string{issued}},
				{"identity.signin_link_", []string{issued, redeemed}},
				{"identity.signinXlink", nil},
				{"identity.signin_link_%", nil},
				{"identity.s_gnin", nil},
				{"identity.%", nil},
			} {
				got := x.DeploymentEvents(t, ctx, read.prefix)
				if want := slices.DeleteFunc(slices.Clone(all), func(event core.Event) bool { return !strings.HasPrefix(event.Kind, read.prefix) }); !reflect.DeepEqual(got, want) && len(got)+len(want) != 0 {
					t.Fatalf("prefix %q returned %d events, want %d", read.prefix, len(got), len(want))
				}
				for _, kind := range []string{issued, redeemed} {
					want := 0
					if slices.Contains(read.kinds, kind) {
						want = 1
					}
					if found := len(eventsNaming(t, got, kind, "signin_link_id", row.ID)); found != want {
						t.Fatalf("prefix %q returned %d %s events of link %s, want %d", read.prefix, found, kind, row.ID, want)
					}
				}
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.run(t, test.email)
			if test.twin {
				c.fresh(t, "fresh-"+test.email)
			}
		})
	}
}

// runRedeemCause: a store that fails while it redeems a link returns that
// failure and changes nothing, and the same link then works once. Only a link
// that cannot be used reads as an invalid credential.
func runRedeemCause(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	if x.DeploymentEvents == nil || x.RevocationSnapshot == nil || x.WorkspaceEvents == nil {
		t.Fatal("conformance fixture must provide DeploymentEvents, RevocationSnapshot, and WorkspaceEvents for the redemption cause cases")
	}
	c := revocationCase{x: x, st: x.Backend, ctx: ctx, owner: owner, second: newForeignWorkspace(t, x, "redeem-cause")}
	for _, tc := range []struct {
		name, email string
		failure     error
	}{
		{"plain failure", "redeem-cause-plain@example.test", errors.New("redemption hook failure")},
		{"retryable failure", "redeem-cause-retry@example.test", fmt.Errorf("redemption hook conflict: %w", store.ErrRetryable)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.grant(t, tc.email, x.Workspace, core.WorkspaceRoleViewer)
			link, err := c.st.IssueInvitationSignInLink(ctx, x.Workspace, tc.email, store.SignInLinkInvitation)
			requireOK(t, err)
			row := c.issued(t, tc.email, link)
			before := c.state(t, tc.email)
			reached := 0
			session, user, err := c.st.RedeemSignInLink(store.WithIdentityTestHook(ctx, func(stage string) error {
				if stage != store.IdentityHookSignInRedeemLocked {
					return nil
				}
				reached++
				return tc.failure
			}), link.Value)
			if reached != 1 {
				t.Fatalf("the redemption reached the hook %d times, want once", reached)
			}
			if !errors.Is(err, tc.failure) || errors.Is(err, core.ErrInvalidCredential) {
				t.Fatalf("failed redemption: error=%v, want its cause and no invalid credential", err)
			}
			if session != (core.DashboardSession{}) || user != (core.IdentityUser{}) {
				t.Fatalf("failed redemption returned session %q for account %q", session.ID, user.ID)
			}
			requireSameState(t, "failed redemption", before, c.state(t, tc.email))
			c.redeemed(t, tc.email, link, row, map[string]core.WorkspaceRole{x.Workspace: core.WorkspaceRoleViewer})
			c.unusable(t, "used link", tc.email, link.Value)
			if sessions := c.state(t, tc.email).table(RevocationSessions); len(sessions) != 1 {
				t.Fatalf("%d sessions, want the one of the redemption", len(sessions))
			}
		})
	}
	t.Run("unusable links", func(t *testing.T) {
		const email = "redeem-cause-inactive@example.test"
		c.unusable(t, "unknown link", email, "cv_signin_unknown")
		c.fresh(t, email)
		link, err := c.st.IssueSignInLink(ctx, email)
		requireOK(t, err)
		_, err = c.st.DeactivateAccount(ctx, email)
		requireOK(t, err)
		c.unusable(t, "deactivated account", email, link.Value)
	})
}

// unusable requires that a link is refused as an invalid credential and that
// the refusal changes nothing.
func (c revocationCase) unusable(t *testing.T, what, email, value string) {
	t.Helper()
	before := c.state(t, email)
	session, user, err := c.st.RedeemSignInLink(c.ctx, value)
	if !errors.Is(err, core.ErrInvalidCredential) || session != (core.DashboardSession{}) || user != (core.IdentityUser{}) {
		t.Fatalf("%s: session=%q account=%q error=%v, want the invalid credential error", what, session.ID, user.ID, err)
	}
	requireSameState(t, what, before, c.state(t, email))
}

// runRedemptionActor checks that redeeming a link attributes each consumed
// invitation's grant to the redeemed account, keeps the inviter as invited_by
// and granted_by, and leaves direct provisioning attributed to the inviter
// (req-accounts-and-membership AC-3.1).
func runRedemptionActor(t *testing.T, x Fixture, ctx context.Context, owner core.IdentityUser) {
	st := x.Backend
	foreign := newForeignWorkspace(t, x, "redeem")
	before := len(workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted"))
	foreignBefore := len(workspaceEventsOf(t, x, foreign, "workspace.membership_granted"))
	_, err := st.GrantWorkspaceRole(ctx, "redeemer@example.test", x.Workspace, core.WorkspaceRoleExecutor)
	requireOK(t, err)
	_, err = st.GrantWorkspaceRole(ctx, "redeemer@example.test", foreign, core.WorkspaceRoleViewer)
	requireOK(t, err)
	link, err := st.IssueInvitationSignInLink(ctx, x.Workspace, "redeemer@example.test", store.SignInLinkInvitation)
	requireOK(t, err)
	// The redeeming request carries a different actor and credential; the
	// recorded actor still comes from the redeemed link's account.
	spoofed := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "spoof", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: "user:spoofed", Role: core.ActorUser})
	session, user, err := st.RedeemSignInLink(spoofed, link.Value)
	requireOK(t, err)
	if session.UserID != "" && session.UserID != user.ID {
		t.Fatalf("session owner=%s user=%s", session.UserID, user.ID)
	}
	auth, err := st.VerifyDashboardSession(ctx, session.Value)
	requireOK(t, err)
	if auth.OwnerUserID != user.ID || user.Email != "redeemer@example.test" {
		t.Fatalf("session owner=%s user=%+v", auth.OwnerUserID, user)
	}
	for _, scope := range []struct {
		workspace string
		before    int
		role      core.WorkspaceRole
	}{{x.Workspace, before, core.WorkspaceRoleExecutor}, {foreign, foreignBefore, core.WorkspaceRoleViewer}} {
		var redemptions []core.Event
		for _, event := range workspaceEventsOf(t, x, scope.workspace, "workspace.membership_granted")[scope.before:] {
			if eventPayload(t, event)["redemption"] == true {
				redemptions = append(redemptions, event)
			}
		}
		if len(redemptions) != 1 {
			t.Fatalf("%s redemption grants=%d", scope.workspace, len(redemptions))
		}
		if redemptions[0].ActorID != store.UserActorID(user.ID) || redemptions[0].ActorRole != core.ActorUser {
			t.Fatalf("%s redemption actor=%s/%s want user:%s", scope.workspace, redemptions[0].ActorID, redemptions[0].ActorRole, user.ID)
		}
		requirePayload(t, redemptions[0], map[string]any{"workspace_id": scope.workspace, "user_id": user.ID, "email": user.Email, "role": scope.role, "invitation": false, "redemption": true, "invited_by": owner.ID, "granted_by": owner.ID})
		caller, err := st.GetCallerIdentity(ctx, user.ID, scope.workspace)
		requireOK(t, err)
		if caller.Role != scope.role {
			t.Fatalf("%s binding role=%s want %s", scope.workspace, caller.Role, scope.role)
		}
	}
	invitations, err := st.ListWorkspaceInvitations(ctx, foreign)
	requireOK(t, err)
	if slices.ContainsFunc(invitations, func(item core.WorkspaceInvitation) bool { return item.Email == "redeemer@example.test" }) {
		t.Fatal("consumed invitation remains pending")
	}

	// Direct provisioning keeps attributing the consumed invitation to the
	// inviter.
	directBefore := len(workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted"))
	_, err = st.GrantWorkspaceRole(ctx, "direct@example.test", x.Workspace, core.WorkspaceRoleViewer)
	requireOK(t, err)
	direct, err := st.ProvisionIdentityUser(ctx, "direct@example.test", "Direct")
	requireOK(t, err)
	var directRedemption []core.Event
	for _, event := range workspaceEventsOf(t, x, x.Workspace, "workspace.membership_granted")[directBefore:] {
		if eventPayload(t, event)["redemption"] == true {
			directRedemption = append(directRedemption, event)
		}
	}
	if len(directRedemption) != 1 || directRedemption[0].ActorID != store.UserActorID(owner.ID) {
		t.Fatalf("direct provisioning redemption events=%+v", directRedemption)
	}
	payload := requirePayload(t, directRedemption[0], map[string]any{"user_id": direct.ID, "granted_by": owner.ID, "redemption": true})
	if _, ok := payload["invited_by"]; ok {
		t.Fatalf("direct provisioning payload gained invited_by: %v", payload)
	}
}

// runResendSerialization holds one side of each race at its email
// serialization through the identity test hook and channels, never sleeps,
// and checks that resend, revocation, and redemption never split a link from
// its audit event (component-identity-membership).
func runResendSerialization(t *testing.T, x Fixture, ctx context.Context) {
	st := x.Backend
	type outcome struct {
		link core.IssuedSignInLink
		err  error
	}
	holdAt := func(stage string) (context.Context, chan struct{}, chan struct{}) {
		locked, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		return store.WithIdentityTestHook(ctx, func(at string) error {
			if at == stage {
				once.Do(func() { close(locked) })
				<-release
			}
			return nil
		}), locked, release
	}
	resentFor := func(email string) int {
		count := 0
		for _, event := range workspaceEventsOf(t, x, x.Workspace, "workspace.invitation_resent") {
			if eventPayload(t, event)["email"] == email {
				count++
			}
		}
		return count
	}
	grant := func(email string) {
		t.Helper()
		_, err := st.GrantWorkspaceRole(ctx, email, x.Workspace, core.WorkspaceRoleViewer)
		requireOK(t, err)
	}

	t.Run("resend holds the lock before revoke", func(t *testing.T) {
		email := "race-resend-first@example.test"
		grant(email)
		hookCtx, locked, release := holdAt(store.IdentityHookInvitationLinkLocked)
		resent := make(chan outcome, 1)
		go func() {
			link, err := st.IssueInvitationSignInLink(hookCtx, x.Workspace, email, store.SignInLinkResend)
			resent <- outcome{link, err}
		}()
		<-locked
		revoked := make(chan error, 1)
		go func() { revoked <- st.RevokeWorkspaceInvitation(ctx, email, x.Workspace) }()
		close(release)
		first := <-resent
		if first.err != nil {
			t.Fatalf("resend holding the lock failed: %v", first.err)
		}
		if err := <-revoked; err != nil {
			t.Fatalf("revoke after resend: %v", err)
		}
		if got := resentFor(email); got != 1 {
			t.Fatalf("resend events=%d want 1 committed with the link", got)
		}
		if _, err := st.IssueInvitationSignInLink(ctx, x.Workspace, email, store.SignInLinkResend); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("resend after revoke error=%v", err)
		}
	})

	t.Run("revoke holds the lock before resend", func(t *testing.T) {
		email := "race-revoke-first@example.test"
		grant(email)
		hookCtx, locked, release := holdAt(store.IdentityHookInvitationRevokeLocked)
		revoked := make(chan error, 1)
		go func() { revoked <- st.RevokeWorkspaceInvitation(hookCtx, email, x.Workspace) }()
		<-locked
		resent := make(chan outcome, 1)
		go func() {
			link, err := st.IssueInvitationSignInLink(ctx, x.Workspace, email, store.SignInLinkResend)
			resent <- outcome{link, err}
		}()
		close(release)
		if err := <-revoked; err != nil {
			t.Fatalf("revoke holding the lock failed: %v", err)
		}
		if second := <-resent; !errors.Is(second.err, store.ErrNotFound) || second.link.Value != "" {
			t.Fatalf("resend after winning revoke link=%q err=%v", second.link.Value, second.err)
		}
		if got := resentFor(email); got != 0 {
			t.Fatalf("refused resend recorded %d events", got)
		}
	})

	t.Run("resend holds the lock before redemption", func(t *testing.T) {
		email := "race-resend-redeem@example.test"
		grant(email)
		earlier, err := st.IssueInvitationSignInLink(ctx, x.Workspace, email, store.SignInLinkInvitation)
		requireOK(t, err)
		hookCtx, locked, release := holdAt(store.IdentityHookInvitationLinkLocked)
		resent := make(chan outcome, 1)
		go func() {
			link, err := st.IssueInvitationSignInLink(hookCtx, x.Workspace, email, store.SignInLinkResend)
			resent <- outcome{link, err}
		}()
		<-locked
		redeemed := make(chan error, 1)
		go func() {
			_, _, err := st.RedeemSignInLink(ctx, earlier.Value)
			redeemed <- err
		}()
		close(release)
		first := <-resent
		if first.err != nil {
			t.Fatalf("resend holding the lock failed: %v", first.err)
		}
		if err := <-redeemed; err == nil {
			t.Fatal("link rotated by the winning resend still redeemed")
		}
		if got := resentFor(email); got != 1 {
			t.Fatalf("resend events=%d", got)
		}
		if _, _, err := st.RedeemSignInLink(ctx, first.link.Value); err != nil {
			t.Fatalf("resent link refused: %v", err)
		}
	})

	t.Run("redemption holds the lock before resend", func(t *testing.T) {
		email := "race-redeem-first@example.test"
		grant(email)
		link, err := st.IssueInvitationSignInLink(ctx, x.Workspace, email, store.SignInLinkInvitation)
		requireOK(t, err)
		hookCtx, locked, release := holdAt(store.IdentityHookSignInRedeemLocked)
		redeemed := make(chan error, 1)
		go func() {
			_, _, err := st.RedeemSignInLink(hookCtx, link.Value)
			redeemed <- err
		}()
		<-locked
		resent := make(chan outcome, 1)
		go func() {
			link, err := st.IssueInvitationSignInLink(ctx, x.Workspace, email, store.SignInLinkResend)
			resent <- outcome{link, err}
		}()
		close(release)
		if err := <-redeemed; err != nil {
			t.Fatalf("redemption holding the lock failed: %v", err)
		}
		if second := <-resent; !errors.Is(second.err, store.ErrNotFound) || second.link.Value != "" {
			t.Fatalf("resend after consuming redemption link=%q err=%v", second.link.Value, second.err)
		}
		if got := resentFor(email); got != 0 {
			t.Fatalf("refused resend recorded %d events", got)
		}
	})

	t.Run("audit failure rolls back the resend", func(t *testing.T) {
		email := "resend-audit-fault@example.test"
		grant(email)
		earlier, err := st.IssueInvitationSignInLink(ctx, x.Workspace, email, store.SignInLinkInvitation)
		requireOK(t, err)
		fault := errors.New("injected resend audit failure")
		faultCtx := store.WithIdentityTestHook(ctx, func(stage string) error {
			if stage == store.IdentityHookInvitationResentAudit {
				return fault
			}
			return nil
		})
		if link, err := st.IssueInvitationSignInLink(faultCtx, x.Workspace, email, store.SignInLinkResend); err == nil || link.Value != "" {
			t.Fatalf("resend with failing audit link=%q err=%v", link.Value, err)
		}
		if got := resentFor(email); got != 0 {
			t.Fatalf("failed resend recorded %d events", got)
		}
		// Nothing rotated: the earlier link still redeems.
		if _, _, err := st.RedeemSignInLink(ctx, earlier.Value); err != nil {
			t.Fatalf("earlier link rotated by a rolled-back resend: %v", err)
		}
	})
}

// Instance administration and membership preservation (DEC-75;
// component-identity-membership, Verification). The shared fixture keeps one
// deployment marker per backend binary, so these cases work against the
// existing marker and restore the conformance token before they return.

func userContext(base context.Context, userID string) context.Context {
	ctx := store.WithCredential(base, core.AuthenticatedCredential{ID: "conformance-" + userID, OwnerUserID: userID, Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser})
}

// systemContext carries the explicit system actor and no credential, so a
// workspace it creates binds nobody (DEC-75(4)).
func systemContext(base context.Context) context.Context {
	return store.WithActor(base, store.Actor{ID: "system", Role: core.ActorSystem})
}

func roleIn(t *testing.T, st store.Backend, ctx context.Context, userID, workspaceID string) core.WorkspaceRole {
	t.Helper()
	caller, err := st.GetCallerIdentity(ctx, userID, workspaceID)
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	requireOK(t, err)
	return caller.Role
}

func memberWith(t *testing.T, st store.Backend, ctx context.Context, email, workspaceID string, role core.WorkspaceRole) core.IdentityUser {
	t.Helper()
	user, err := st.ProvisionIdentityUser(ctx, email, "Member "+string(role))
	requireOK(t, err)
	_, err = st.GrantWorkspaceRole(ctx, user.Email, workspaceID, role)
	requireOK(t, err)
	return user
}

// runInstanceAdministrationOwnerOnly proves that only the marker owner is the
// instance-administration principal and that no workspace role confers it
// (DEC-75(1)).
func runInstanceAdministrationOwnerOnly(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := bootstrapOwner(t, x)
	if allowed, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || !allowed {
		t.Fatalf("marker owner admitted=%t err=%v", allowed, err)
	}
	foreign := newForeignWorkspace(t, x, "instance-admin")
	foreignOperator := memberWith(t, st, ctx, "foreign-operator-"+x.Workspace+"@example.test", foreign, core.WorkspaceRoleOperator)
	if allowed, err := st.AuthorizeInstanceAdministration(ctx, foreignOperator.ID); err != nil || allowed {
		t.Fatalf("operator of another workspace admitted=%t err=%v", allowed, err)
	}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		member := memberWith(t, st, ctx, "instance-"+string(role)+"-"+x.Workspace+"@example.test", x.Workspace, role)
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, member.ID); err != nil || allowed {
			t.Fatalf("%s admitted=%t err=%v", role, allowed, err)
		}
		// The role table is unchanged: workspace authority still follows it.
		for _, capability := range []core.Capability{core.CapabilityViewWorkspace, core.CapabilityManageWorkspace, core.CapabilityManageMembership} {
			allowed, err := st.AuthorizeWorkspace(ctx, member.ID, x.Workspace, capability)
			requireOK(t, err)
			if allowed != core.RoleAllows(role, capability) {
				t.Fatalf("%s %s allowed=%t want %t", role, capability, allowed, !allowed)
			}
		}
	}
	for _, unknown := range []string{"", "usr_unknown_" + x.Workspace} {
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, unknown); err != nil || allowed {
			t.Fatalf("unknown account %q admitted=%t err=%v", unknown, allowed, err)
		}
	}
}

// runWorkspaceCreatorAuthority proves the workspace-creator half of the
// workspace-creation predicate on every backend: AuthorizeDeployment with
// manage_workspace admits an active account holding an operator binding in
// any workspace and nobody else, while AuthorizeInstanceAdministration stays
// owner-only, and demoting or revoking the last operator binding withdraws
// the right (req-accounts-and-membership AC-1.4; DEC-75(2)).
func runWorkspaceCreatorAuthority(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := bootstrapOwner(t, x)
	creator := func(userID string) bool {
		t.Helper()
		allowed, err := st.AuthorizeDeployment(ctx, userID, core.CapabilityManageWorkspace)
		requireOK(t, err)
		return allowed
	}
	if !creator(owner.ID) {
		t.Fatal("marker owner holding an operator binding is not a workspace creator")
	}
	foreign := newForeignWorkspace(t, x, "creator")
	foreignOperator := memberWith(t, st, ctx, "creator-foreign-operator-"+x.Workspace+"@example.test", foreign, core.WorkspaceRoleOperator)
	if !creator(foreignOperator.ID) {
		t.Fatal("operator of only another workspace is not a workspace creator")
	}
	members := map[core.WorkspaceRole]core.IdentityUser{}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		members[role] = memberWith(t, st, ctx, "creator-"+string(role)+"-"+x.Workspace+"@example.test", x.Workspace, role)
		if got, want := creator(members[role].ID), role == core.WorkspaceRoleOperator; got != want {
			t.Fatalf("%s workspace creator=%t want %t", role, got, want)
		}
	}
	for _, user := range []core.IdentityUser{foreignOperator, members[core.WorkspaceRoleOperator], members[core.WorkspaceRoleContributor]} {
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, user.ID); err != nil || allowed {
			t.Fatalf("%s admitted as instance administrator=%t err=%v", user.Email, allowed, err)
		}
	}
	for _, unknown := range []string{"", "usr_unknown_creator_" + x.Workspace} {
		if creator(unknown) {
			t.Fatalf("unknown account %q is a workspace creator", unknown)
		}
	}
	// Demoting the last operator binding to maintainer withdraws the right.
	_, err := st.GrantWorkspaceRole(ctx, members[core.WorkspaceRoleOperator].Email, x.Workspace, core.WorkspaceRoleMaintainer)
	requireOK(t, err)
	if creator(members[core.WorkspaceRoleOperator].ID) {
		t.Fatal("demoted former operator is still a workspace creator")
	}
	// Revoking the last operator binding withdraws it too.
	revoked := memberWith(t, st, ctx, "creator-revoked-"+x.Workspace+"@example.test", x.Workspace, core.WorkspaceRoleOperator)
	if !creator(revoked.ID) {
		t.Fatal("operator is not a workspace creator before revocation")
	}
	requireOK(t, st.RevokeWorkspaceRole(ctx, revoked.ID, x.Workspace))
	if creator(revoked.ID) {
		t.Fatal("revoked former operator is still a workspace creator")
	}
}

// FreshDeployment opens an empty backend: no organization, account, marker,
// or workspace. Deactivate marks an account deactivated through the
// backend's native seam, because deactivation is not part of store.Backend.
type FreshDeployment struct {
	Open       func(*testing.T) store.Backend
	Deactivate func(*testing.T, store.Backend, string)
	// DeploymentEvents counts deployment ledger rows of one kind, when the
	// backend exposes them to its test binary.
	DeploymentEvents func(*testing.T, store.Backend, string) int
}

// RunFreshDeploymentBootstrap proves the empty-deployment rules of DEC-75 on
// one backend: the configured identity becomes the owner without a marker,
// neither account age nor an operator binding selects it, the first workspace
// of an empty registry binds only the owner, an owner without bindings is
// the principal, a revoked deployment token fails while a new one is reissued
// to the same owner, a deactivated owner fails closed, and a deactivated
// operator loses the workspace-creator right while its binding remains.
func RunFreshDeploymentBootstrap(t *testing.T, fresh FreshDeployment) {
	t.Run("NoMarkerUsesConfiguredIdentity", func(t *testing.T) {
		st := fresh.Open(t)
		ctx := systemContext(t.Context())
		older, err := st.ProvisionIdentityUser(ctx, "older@example.test", "Older Account")
		requireOK(t, err)
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, older.ID); err != nil || allowed {
			t.Fatalf("deployment without a marker admitted=%t err=%v", allowed, err)
		}
		identity := config.FirstOperatorIdentity{OrganizationName: "Fresh", Email: "Configured@Example.test", DisplayName: "Configured"}
		changed, err := st.BootstrapIdentity(ctx, identity, "fresh-token")
		requireOK(t, err)
		if !changed {
			t.Fatal("first bootstrap reported no change")
		}
		owner, err := st.VerifyPersonalAccessToken(ctx, "fresh-token")
		requireOK(t, err)
		if owner.Email != "configured@example.test" || owner.ID == older.ID {
			t.Fatalf("owner=%+v older=%s", owner, older.ID)
		}
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || !allowed {
			t.Fatalf("owner without bindings admitted=%t err=%v", allowed, err)
		}
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, older.ID); err != nil || allowed {
			t.Fatalf("older account admitted=%t err=%v", allowed, err)
		}
		listed, err := st.ListWorkspacesForUser(ctx, owner.ID)
		requireOK(t, err)
		if len(listed) != 0 {
			t.Fatalf("bootstrap bound the owner before any workspace: %+v", listed)
		}

		first := "fresh-first"
		firstCtx := store.WithWorkspace(ctx, first)
		seeded, err := st.BootstrapWorkspaceConfig(firstCtx, &config.Config{Workspace: first})
		requireOK(t, err)
		if !seeded {
			t.Fatal("first workspace not seeded")
		}
		if role := roleIn(t, st, ctx, owner.ID, first); role != core.WorkspaceRoleOperator {
			t.Fatalf("first workspace owner role=%q", role)
		}
		if role := roleIn(t, st, ctx, older.ID, first); role != "" {
			t.Fatalf("older account bound as %s", role)
		}
		ownerCtx := userContext(ctx, owner.ID)
		second := memberWith(t, st, ownerCtx, "fresh-second@example.test", first, core.WorkspaceRoleOperator)
		_, err = st.GrantWorkspaceRole(userContext(ctx, second.ID), owner.Email, first, core.WorkspaceRoleViewer)
		requireOK(t, err)
		if _, err := st.BootstrapWorkspaceConfig(firstCtx, &config.Config{Workspace: first}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.BootstrapIdentity(ctx, identity, "fresh-token"); err != nil {
			t.Fatal(err)
		}
		if role := roleIn(t, st, ctx, owner.ID, first); role != core.WorkspaceRoleViewer {
			t.Fatalf("repeated initialization rewrote the demotion: %q", role)
		}
		later := "fresh-later"
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, later), &config.Config{Workspace: later}); err != nil {
			t.Fatal(err)
		}
		if role := roleIn(t, st, ctx, owner.ID, later); role != "" {
			t.Fatalf("populated registry bound the owner as %s", role)
		}
	})
	t.Run("ConfiguredBeatsActiveOperator", func(t *testing.T) {
		// Without a marker the configured account owns the deployment token,
		// even when another active account already operates a workspace
		// (DEC-275; component-identity-membership).
		st := fresh.Open(t)
		ctx := systemContext(t.Context())
		operator, err := st.ProvisionIdentityUser(ctx, "existing-operator@example.test", "Existing Operator")
		requireOK(t, err)
		const workspace = "fresh-operated"
		_, err = st.CreateWorkspace(store.WithWorkspace(userContext(ctx, operator.ID), workspace), workspace, "Fresh Operated", &config.Config{Workspace: workspace})
		requireOK(t, err)
		if operator.Status != "active" {
			t.Fatalf("existing operator status=%q, want active", operator.Status)
		}
		if caller, err := st.GetCallerIdentity(ctx, operator.ID, ""); err != nil || caller.ID != operator.ID {
			t.Fatalf("existing operator identity=%+v err=%v", caller, err)
		}
		if role := roleIn(t, st, ctx, operator.ID, workspace); role != core.WorkspaceRoleOperator {
			t.Fatalf("existing operator role=%q, want operator", role)
		}
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, operator.ID); err != nil || allowed {
			t.Fatalf("existing operator admitted before bootstrap=%t err=%v", allowed, err)
		}

		changed, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Fresh", Email: "configured-owner@example.test", DisplayName: "Configured Owner"}, "fresh-configured")
		requireOK(t, err)
		if !changed {
			t.Fatal("first bootstrap reported no change")
		}
		owner, err := st.VerifyPersonalAccessToken(ctx, "fresh-configured")
		requireOK(t, err)
		if owner.ID == operator.ID {
			t.Fatalf("deployment token selected existing operator %s (%s)", owner.ID, owner.Email)
		}
		if owner.Email != "configured-owner@example.test" {
			t.Fatalf("deployment token owner email=%q, want configured-owner@example.test", owner.Email)
		}
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || !allowed {
			t.Fatalf("configured owner admitted=%t err=%v, want admitted", allowed, err)
		}
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, operator.ID); err != nil || allowed {
			t.Fatalf("existing operator admitted as administrator: admitted=%t err=%v", allowed, err)
		}
	})
	t.Run("RevokedAndDeactivatedOwner", func(t *testing.T) {
		st := fresh.Open(t)
		ctx := systemContext(t.Context())
		identity := config.FirstOperatorIdentity{OrganizationName: "Fresh", Email: "owner@example.test", DisplayName: "Owner"}
		_, err := st.BootstrapIdentity(ctx, identity, "fresh-one")
		requireOK(t, err)
		owner, err := st.VerifyPersonalAccessToken(ctx, "fresh-one")
		requireOK(t, err)
		tokens, err := st.ListOwnPersonalAccessTokens(ctx, owner.ID)
		requireOK(t, err)
		markerID := ""
		for _, token := range tokens {
			if token.DeploymentCredential {
				markerID = token.ID
			}
		}
		if markerID == "" {
			t.Fatalf("no deployment marker among %+v", tokens)
		}
		_, err = st.RevokeOwnPersonalAccessToken(userContext(ctx, owner.ID), owner.ID, markerID)
		requireOK(t, err)
		if _, err := st.BootstrapIdentity(ctx, identity, "fresh-one"); err == nil || !strings.Contains(err.Error(), "legacy token revoked") {
			t.Fatalf("revoked deployment token restart err=%v", err)
		}
		if _, err := st.VerifyPersonalAccessToken(ctx, "fresh-one"); err == nil {
			t.Fatal("revoked deployment token authenticates")
		}
		other := config.FirstOperatorIdentity{OrganizationName: "Other", Email: "other@example.test", DisplayName: "Other"}
		if _, err := st.BootstrapIdentity(ctx, other, "fresh-two"); err != nil {
			t.Fatal(err)
		}
		reissued, err := st.VerifyPersonalAccessToken(ctx, "fresh-two")
		requireOK(t, err)
		if reissued.ID != owner.ID {
			t.Fatalf("reissue selected %s, want owner %s", reissued.ID, owner.ID)
		}
		if fresh.DeploymentEvents != nil {
			if healed := fresh.DeploymentEvents(t, st, "identity.legacy_bindings_healed"); healed != 0 {
				t.Fatalf("healing events=%d", healed)
			}
		}
		fresh.Deactivate(t, st, owner.ID)
		if allowed, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || allowed {
			t.Fatalf("deactivated owner admitted=%t err=%v", allowed, err)
		}
		if _, err := st.BootstrapIdentity(ctx, other, "fresh-two"); err == nil || !strings.Contains(err.Error(), "deactivated") {
			t.Fatalf("deactivated owner restart err=%v", err)
		}
		if _, err := st.VerifyPersonalAccessToken(ctx, "fresh-two"); err == nil {
			t.Fatal("deactivated owner's deployment token authenticates")
		}
	})
	t.Run("DeactivatedOperatorLosesCreationAuthority", func(t *testing.T) {
		st := fresh.Open(t)
		ctx := systemContext(t.Context())
		identity := config.FirstOperatorIdentity{OrganizationName: "Fresh", Email: "owner@example.test", DisplayName: "Owner"}
		_, err := st.BootstrapIdentity(ctx, identity, "fresh-creator")
		requireOK(t, err)
		owner, err := st.VerifyPersonalAccessToken(ctx, "fresh-creator")
		requireOK(t, err)
		first := "fresh-creator-first"
		seeded, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, first), &config.Config{Workspace: first})
		requireOK(t, err)
		if !seeded {
			t.Fatal("first workspace not seeded")
		}
		operator := memberWith(t, st, userContext(ctx, owner.ID), "fresh-creator-operator@example.test", first, core.WorkspaceRoleOperator)
		check := func(userID string) (isOwner, isCreator bool) {
			t.Helper()
			isOwner, err := st.AuthorizeInstanceAdministration(ctx, userID)
			requireOK(t, err)
			isCreator, err = st.AuthorizeDeployment(ctx, userID, core.CapabilityManageWorkspace)
			requireOK(t, err)
			return isOwner, isCreator
		}
		if isOwner, isCreator := check(operator.ID); isOwner || !isCreator {
			t.Fatalf("active operator owner=%t creator=%t, want false and true", isOwner, isCreator)
		}
		// Deactivation keeps the binding row and withdraws both checks
		// (DEC-75(2)).
		fresh.Deactivate(t, st, operator.ID)
		if isOwner, isCreator := check(operator.ID); isOwner || isCreator {
			t.Fatalf("deactivated operator owner=%t creator=%t", isOwner, isCreator)
		}
		members, err := st.ListWorkspaceMembers(ctx, owner.ID, first)
		requireOK(t, err)
		bound := false
		for _, member := range members {
			bound = bound || member.UserID == operator.ID
		}
		if !bound {
			t.Fatalf("deactivation removed the operator binding: %+v", members)
		}
	})
}

// accountCase is one fresh deployment for the account status cases, with a
// second workspace. It reads everything that belongs to an account around each
// act.
type accountCase struct {
	*oauthCase
	second     string
	production bool
}

func newAccountCase(t *testing.T, factory Factory) *accountCase {
	t.Helper()
	c := &accountCase{oauthCase: newOAuthCase(t, factory), production: factory.ProductionCapable}
	x := c.x
	if x.DeploymentEvents == nil || x.ReactivateUser == nil || x.RevocationSnapshot == nil || x.WorkspaceEvents == nil || x.AccountTokenRows == nil {
		t.Fatal("conformance fixture must provide DeploymentEvents, ReactivateUser, RevocationSnapshot, WorkspaceEvents, and AccountTokenRows for the account status cases")
	}
	if factory.ProductionCapable && x.AwaitIdentityWait == nil {
		t.Fatal("a database fixture must provide AwaitIdentityWait for the account status cases")
	}
	c.second = newForeignWorkspace(t, x, "account")
	return c
}

// accountActCase is one of the two acts, with what it leaves.
type accountActCase struct {
	name, status, kind string
	run                func(store.Backend, context.Context, string) (store.AccountStatusResult, error)
}

var (
	deactivateAct = accountActCase{"deactivate", "deactivated", "identity.account_deactivated", store.Backend.DeactivateAccount}
	reactivateAct = accountActCase{"reactivate", "active", "identity.account_reactivated", store.Backend.ReactivateAccount}
)

func accountResult(status string, others int, named ...string) store.AccountStatusResult {
	if named == nil {
		named = []string{}
	}
	return store.AccountStatusResult{Status: status, WorkspacesWithoutActiveOperator: named, OtherWorkspacesWithoutActiveOperator: others}
}

// accountState is every stored thing that an account status act could change.
type accountState struct {
	revocationState
	tokens []string
	oauth  []OAuthStoredRow
	tasks  []string
}

func (c *accountCase) snapshot(t *testing.T, user core.IdentityUser, tasks ...string) accountState {
	t.Helper()
	state := accountState{
		revocationState: revocationCase{x: c.x, st: c.st, ctx: c.ctx, owner: c.owner, second: c.second}.state(t, user.Email),
		oauth:           c.hooks.rows(t, c.ctx),
	}
	if user.ID != "" {
		state.tokens = c.x.AccountTokenRows(t, c.ctx, user.ID)
	}
	for _, id := range tasks {
		task, err := c.st.GetTask(c.ctx, id)
		requireOK(t, err)
		events, err := c.st.ListEvents(c.ctx, id)
		requireOK(t, err)
		state.tasks = append(state.tasks, oauthJSONText(t, task), oauthJSONText(t, events))
	}
	return state
}

// requireSameCredentials compares the stored credentials and tasks, and names
// only which kind differs, because a row holds a digest.
func requireSameCredentials(t *testing.T, what string, before, after accountState) {
	t.Helper()
	if !slices.Equal(before.tokens, after.tokens) {
		t.Fatalf("%s: stored access tokens differ, %d before and %d after", what, len(before.tokens), len(after.tokens))
	}
	if !reflect.DeepEqual(before.oauth, after.oauth) {
		t.Fatalf("%s: stored OAuth rows differ, %d before and %d after", what, len(before.oauth), len(after.oauth))
	}
	if !slices.Equal(before.tasks, after.tasks) {
		t.Fatalf("%s: a task or its events differ", what)
	}
}

func requireSameAccount(t *testing.T, what string, before, after accountState) {
	t.Helper()
	requireSameState(t, what, before.revocationState, after.revocationState)
	requireSameCredentials(t, what, before, after)
}

// requireStatusOnly requires exactly one new event, which names the act, the
// actor and the account and holds no other key, and then that the stored
// status is the only other change.
func (c *accountCase) requireStatusOnly(t *testing.T, act accountActCase, actor core.Actor, user core.IdentityUser, before, after accountState) {
	t.Helper()
	added := requireAppended(t, act.name+" deployment ledger", before.deployment, after.deployment)
	if len(added) != 1 {
		t.Fatalf("%s recorded %d deployment events, want 1", act.name, len(added))
	}
	if added[0].Kind != act.kind || added[0].ActorID != actor.ID || added[0].ActorRole != actor.Role {
		t.Fatalf("%s event kind=%s actor=%s role=%s, want %s by %+v", act.name, added[0].Kind, added[0].ActorID, added[0].ActorRole, act.kind, actor)
	}
	if payload := eventPayload(t, added[0]); !reflect.DeepEqual(payload, map[string]any{"user_id": user.ID, "email": user.Email}) {
		t.Fatalf("%s event payload has %d keys or other values than the account's ID and email", act.name, len(payload))
	}
	was := map[string]string{"deactivated": "active", "active": "deactivated"}[act.status]
	want, changed := slices.Clone(before.rows), 0
	for i, row := range want {
		if row.Table == RevocationUsers && row.Value == was && strings.Count(row.Record, `"`+was+`"`) == 1 {
			want[i].Value = act.status
			want[i].Record = strings.Replace(row.Record, `"`+was+`"`, `"`+act.status+`"`, 1)
			changed++
		}
	}
	if changed != 1 {
		t.Fatalf("%s: %d stored accounts were %s before the act, want 1", act.name, changed, was)
	}
	requireSameRows(t, act.name, want, after.rows)
	for workspace := range before.workspace {
		if extra := requireAppended(t, act.name+" ledger of "+workspace, before.workspace[workspace], after.workspace[workspace]); len(extra) != 0 {
			t.Fatalf("%s recorded %d events in %s, first %s", act.name, len(extra), workspace, extra[0].Kind)
		}
	}
	requireSameCredentials(t, act.name, before, after)
}

func (c *accountCase) ownerActor() core.Actor {
	return core.Actor{ID: "user:" + c.owner.ID, Role: core.ActorUser}
}

func (c *accountCase) act(t *testing.T, act accountActCase, ctx context.Context, email string, want store.AccountStatusResult) {
	t.Helper()
	got, err := act.run(c.st, ctx, email)
	if err != nil {
		t.Fatalf("%s: %v", act.name, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s answered %+v, want %+v", act.name, got, want)
	}
}

// grantIn gives the account of email a role as the owner.
func (c *accountCase) grantIn(t *testing.T, email, workspace string, role core.WorkspaceRole) core.MembershipGrant {
	t.Helper()
	granted, err := c.st.GrantWorkspaceRole(c.ctx, email, workspace, role)
	requireOK(t, err)
	return granted
}

// session signs email in through a fresh link.
func (c *accountCase) session(t *testing.T, email string) core.DashboardSession {
	t.Helper()
	link, err := c.st.IssueSignInLink(systemContext(c.x.Context), email)
	requireOK(t, err)
	session, _, err := c.st.RedeemSignInLink(c.x.Context, link.Value)
	requireOK(t, err)
	return session
}

// runAccountDeactivation covers the two acts that turn an account off and on.
// case: AC-1.6
func runAccountDeactivation(t *testing.T, factory Factory) {
	for _, test := range []struct {
		name string
		run  func(*testing.T, *accountCase)
	}{
		{"Preserve", accountPreserve},
		{"Credentials", accountCredentials},
		{"Repeat", accountRepeat},
		{"Unknown", accountUnknown},
		{"Normalized", accountNormalized},
		{"Ledger", accountLedger},
		{"AuditFailure", accountAuditFailure},
		{"Protected", accountProtected},
		{"Refused", accountRefused},
		{"Operators", accountOperators},
		{"Archived", accountArchived},
		{"Rebuild", accountRebuild},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, newAccountCase(t, factory)) })
	}
	t.Run("Concurrent", func(t *testing.T) { accountConcurrent(t, factory) })
}

// accountPreserve proves that neither act touches a role, a pending
// invitation, a sign-in link, or a task assignment, and that the kept link then
// turns the kept invitation into a role.
func accountPreserve(t *testing.T, c *accountCase) {
	user := c.user(t, "account-preserve@example.test")
	third := newForeignWorkspace(t, c.x, "account-third")
	c.grantIn(t, user.Email, c.x.Workspace, core.WorkspaceRoleContributor)
	c.grantIn(t, user.Email, third, core.WorkspaceRoleOperator)
	// An invitation of an existing account stays pending only when the account
	// was off at the grant.
	deactivateUser(t, c.x, c.ctx, user.ID)
	if granted := c.grantIn(t, user.Email, c.second, core.WorkspaceRoleMaintainer); !granted.Invitation {
		t.Fatal("a grant to a deactivated account made no invitation")
	}
	c.x.ReactivateUser(t, c.ctx, user.ID)
	link, err := c.st.IssueSignInLink(systemContext(c.x.Context), user.Email)
	requireOK(t, err)
	task := createTask(t, c.st, c.ctx, c.x.Workspace, core.TaskQueued, core.StageImplement)
	if _, err := taskops.New(c.st).SetAssignee(c.ctx, task, user.ID); err != nil {
		t.Fatal(err)
	}

	before := c.snapshot(t, user, task)
	if roles := before.roles(RevocationBindings); !maps.Equal(roles, map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleContributor, third: core.WorkspaceRoleOperator}) {
		t.Fatalf("roles before the acts=%v", roles)
	}
	if invited := before.roles(RevocationInvitations); !maps.Equal(invited, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleMaintainer}) || len(before.table(RevocationLinks)) != 1 {
		t.Fatalf("invitations=%v links=%d before the acts", invited, len(before.table(RevocationLinks)))
	}
	if stored, err := c.st.GetTask(c.ctx, task); err != nil || stored.Assignee == nil || stored.Assignee.UserID != user.ID {
		t.Fatalf("the task is not assigned to the account before the acts: err=%v", err)
	}

	// The owner has no role in the third workspace, so it is only counted.
	c.act(t, deactivateAct, c.ctx, user.Email, accountResult("deactivated", 1))
	off := c.snapshot(t, user, task)
	c.requireStatusOnly(t, deactivateAct, c.ownerActor(), user, before, off)
	c.act(t, reactivateAct, c.ctx, user.Email, accountResult("active", 0))
	on := c.snapshot(t, user, task)
	c.requireStatusOnly(t, reactivateAct, c.ownerActor(), user, off, on)
	requireSameRows(t, "both acts together", before.rows, on.rows)

	// The kept link still opens a session for the same account, and turns the
	// invitation that both acts kept into a role.
	links := revocationCase{x: c.x, st: c.st, ctx: c.ctx, owner: c.owner, second: c.second}
	row := links.issued(t, user.Email, link)
	if row.UserID != user.ID {
		t.Fatalf("the kept link names account %q, want %s", row.UserID, user.ID)
	}
	links.redeemed(t, user.Email, link, row, map[string]core.WorkspaceRole{
		c.x.Workspace: core.WorkspaceRoleContributor, third: core.WorkspaceRoleOperator, c.second: core.WorkspaceRoleMaintainer,
	})
	links.usedUp(t, user.Email, link)
}

// accountCredentials proves that each kind of credential works before the
// account is turned off, is refused while it is off without being used up, and
// works again with the same value.
func accountCredentials(t *testing.T, c *accountCase) {
	const password = "account status password"
	user := c.user(t, "account-credentials@example.test")
	c.grantIn(t, user.Email, c.x.Workspace, core.WorkspaceRoleExecutor)
	pat, err := c.st.IssueOwnPersonalAccessToken(userContext(c.x.Context, user.ID), user.ID, "kept")
	requireOK(t, err)
	ended, err := c.st.IssueOwnPersonalAccessToken(userContext(c.x.Context, user.ID), user.ID, "ended")
	requireOK(t, err)
	_, err = c.st.RevokeOwnPersonalAccessToken(userContext(c.x.Context, user.ID), user.ID, ended.ID)
	requireOK(t, err)
	session := c.session(t, user.Email)
	endedSession := c.session(t, user.Email)
	requireOK(t, c.st.RevokeDashboardSession(c.x.Context, user.ID, endedSession.ID))
	requireOK(t, c.st.SetOwnPassword(c.x.Context, user.ID, session.ID, "", password))
	client := c.client(t, "Account Client")
	pair := c.grant(t, user.ID, client.ID, client.Name)

	// uses tries every credential. A sign-in opens a session and a refresh
	// rotates its token, so those run only when rotate is set.
	uses := func(t *testing.T, works, rotate bool) {
		t.Helper()
		check := func(name string, err error, refusals ...error) {
			t.Helper()
			if works && err != nil {
				t.Fatalf("%s failed: %v", name, err)
			}
			if !works && !slices.ContainsFunc(refusals, func(want error) bool { return errors.Is(err, want) }) {
				t.Fatalf("%s of a deactivated account: err=%v, want a refusal", name, err)
			}
		}
		_, err := c.st.VerifyCredential(c.x.Context, pat.Value)
		check("access token", err, core.ErrInvalidCredential)
		_, err = c.st.VerifyPersonalAccessToken(c.x.Context, pat.Value)
		check("personal access token", err, core.ErrInvalidCredential)
		_, err = c.st.VerifyDashboardSession(c.x.Context, session.Value)
		check("session", err, core.ErrInvalidCredential)
		_, err = c.st.VerifyOAuthAccessToken(c.x.Context, pair.AccessToken)
		check("OAuth access token", err, core.ErrInvalidCredential)
		_, err = c.st.GetCallerIdentity(store.WithWorkspaceRoleMemo(c.x.Context), user.ID, c.x.Workspace)
		check("caller identity", err, store.ErrNotFound)
		if !works || rotate {
			_, _, err = c.st.SignInWithPassword(c.x.Context, user.Email, password)
			check("password", err, core.ErrInvalidCredential)
			_, err = c.refresh(c.x.Context, pair)
			check("OAuth refresh token", err, store.ErrOAuthTokenInvalid)
		}
		// A credential that its person ended stays ended in every state.
		if _, err := c.st.VerifyCredential(c.x.Context, ended.Value); !errors.Is(err, core.ErrInvalidCredential) {
			t.Fatalf("the revoked access token: err=%v", err)
		}
		if _, err := c.st.VerifyDashboardSession(c.x.Context, endedSession.Value); !errors.Is(err, core.ErrInvalidCredential) {
			t.Fatalf("the revoked session: err=%v", err)
		}
		// The role itself stays stored, whatever the account's status.
		if allowed, err := c.st.AuthorizeWorkspace(store.WithWorkspaceRoleMemo(c.x.Context), user.ID, c.x.Workspace, core.CapabilityClaimWork); err != nil || !allowed {
			t.Fatalf("stored role allows=%v err=%v", allowed, err)
		}
	}
	uses(t, true, false)
	before := c.snapshot(t, user)
	if len(before.tokens) != 2 || len(before.table(RevocationSessions)) != 2 || len(before.oauth) == 0 {
		t.Fatalf("stored tokens=%d sessions=%d OAuth rows=%d before the acts", len(before.tokens), len(before.table(RevocationSessions)), len(before.oauth))
	}
	c.act(t, deactivateAct, c.ctx, user.Email, accountResult("deactivated", 0))
	off := c.snapshot(t, user)
	c.requireStatusOnly(t, deactivateAct, c.ownerActor(), user, before, off)
	uses(t, false, false)
	requireSameAccount(t, "refused uses", off, c.snapshot(t, user))
	c.act(t, reactivateAct, c.ctx, user.Email, accountResult("active", 0))
	c.requireStatusOnly(t, reactivateAct, c.ownerActor(), user, off, c.snapshot(t, user))
	uses(t, true, true)
	if rotated := c.snapshot(t, user); reflect.DeepEqual(rotated.oauth, before.oauth) || len(rotated.table(RevocationSessions)) != 3 {
		t.Fatalf("the uses after the reactivation left %d sessions or the same OAuth rows, so a snapshot sees no use", len(rotated.table(RevocationSessions)))
	}
}

// accountRepeat proves that a repeat answers the same and changes nothing.
func accountRepeat(t *testing.T, c *accountCase) {
	user := c.user(t, "account-repeat@example.test")
	c.grantIn(t, c.owner.Email, c.second, core.WorkspaceRoleViewer)
	c.grantIn(t, user.Email, c.second, core.WorkspaceRoleOperator)
	// The account is active, so its reactivation is already a repeat.
	before := c.snapshot(t, user)
	c.act(t, reactivateAct, c.ctx, user.Email, accountResult("active", 0))
	requireSameAccount(t, "reactivating an active account", before, c.snapshot(t, user))
	for _, step := range []struct {
		act  accountActCase
		want store.AccountStatusResult
	}{{deactivateAct, accountResult("deactivated", 0, c.second)}, {reactivateAct, accountResult("active", 0)}} {
		before := c.snapshot(t, user)
		c.act(t, step.act, c.ctx, user.Email, step.want)
		first := c.snapshot(t, user)
		c.requireStatusOnly(t, step.act, c.ownerActor(), user, before, first)
		for range 2 {
			c.act(t, step.act, c.ctx, user.Email, step.want)
			requireSameAccount(t, "repeat of "+step.act.name, first, c.snapshot(t, user))
		}
	}
}

func accountUnknown(t *testing.T, c *accountCase) {
	known := c.user(t, "account-known@example.test")
	invited := "account-invited@example.test"
	c.grantIn(t, invited, c.second, core.WorkspaceRoleViewer)
	for _, act := range []accountActCase{deactivateAct, reactivateAct} {
		// An address that only holds an invitation has no account either.
		for _, email := range []string{"account-unknown@example.test", invited} {
			before := c.snapshot(t, core.IdentityUser{Email: email})
			got, err := act.run(c.st, c.ctx, email)
			if !errors.Is(err, store.ErrNotFound) || !reflect.DeepEqual(got, store.AccountStatusResult{}) {
				t.Fatalf("%s of %s answered %+v, %v, want not found", act.name, email, got, err)
			}
			requireSameAccount(t, act.name+" of no account", before, c.snapshot(t, core.IdentityUser{Email: email}))
		}
		before := c.snapshot(t, known)
		c.act(t, act, c.ctx, known.Email, accountResult(act.status, 0))
		c.requireStatusOnly(t, act, c.ownerActor(), known, before, c.snapshot(t, known))
	}
}

func accountNormalized(t *testing.T, c *accountCase) {
	user := c.user(t, "account-normal@example.test")
	for _, act := range []accountActCase{deactivateAct, reactivateAct} {
		before := c.snapshot(t, user)
		for _, invalid := range []string{"", "account-normal", "Normal <account-normal@example.test>"} {
			if got, err := act.run(c.st, c.ctx, invalid); err == nil || errors.Is(err, store.ErrNotFound) || !reflect.DeepEqual(got, store.AccountStatusResult{}) {
				t.Fatalf("%s of %q answered %+v, %v, want an address error", act.name, invalid, got, err)
			}
		}
		requireSameAccount(t, act.name+" of an invalid address", before, c.snapshot(t, user))
		c.act(t, act, c.ctx, "  Account-NORMAL@Example.Test\t", accountResult(act.status, 0))
		c.requireStatusOnly(t, act, c.ownerActor(), user, before, c.snapshot(t, user))
	}
}

// accountLedger proves who each event names: the administrator, or the host
// command when a person runs it on the server.
func accountLedger(t *testing.T, c *accountCase) {
	user := c.user(t, "account-ledger@example.test")
	host := store.WithActor(c.x.Context, store.HostAccountActor())
	for _, step := range []struct {
		act   accountActCase
		ctx   context.Context
		actor core.Actor
	}{
		{deactivateAct, c.ctx, c.ownerActor()},
		{reactivateAct, c.ctx, c.ownerActor()},
		{deactivateAct, c.ctx, c.ownerActor()},
		{reactivateAct, host, core.Actor{ID: "conveyor-cli", Role: core.ActorSystem}},
	} {
		before := c.snapshot(t, user)
		c.act(t, step.act, step.ctx, user.Email, accountResult(step.act.status, 0))
		c.requireStatusOnly(t, step.act, step.actor, user, before, c.snapshot(t, user))
	}
	if events := c.x.DeploymentEvents(t, c.ctx, "identity.account_"); len(events) != 4 {
		t.Fatalf("the ledger holds %d account status events, want 4", len(events))
	}
}

// accountAuditFailure proves that an act whose event cannot be recorded leaves
// the account as it was.
func accountAuditFailure(t *testing.T, c *accountCase) {
	user := c.user(t, "account-audit@example.test")
	c.grantIn(t, user.Email, c.second, core.WorkspaceRoleOperator)
	broken := errors.New("the event cannot be recorded")
	for _, act := range []accountActCase{deactivateAct, reactivateAct} {
		before := c.snapshot(t, user)
		reached := 0
		failing := store.WithIdentityTestHook(c.ctx, func(stage string) error {
			if stage != store.IdentityHookAccountStatusAudit {
				return nil
			}
			reached++
			return broken
		})
		if got, err := act.run(c.st, failing, user.Email); !errors.Is(err, broken) || !reflect.DeepEqual(got, store.AccountStatusResult{}) {
			t.Fatalf("%s without its event answered %+v, %v", act.name, got, err)
		}
		if reached != 1 {
			t.Fatalf("%s reached the audit step %d times, want 1", act.name, reached)
		}
		requireSameAccount(t, act.name+" without its event", before, c.snapshot(t, user))
		// The same account and act succeed once the event can be recorded.
		others := 0
		if act.status == "deactivated" {
			others = 1
		}
		c.act(t, act, c.ctx, user.Email, accountResult(act.status, others))
		c.requireStatusOnly(t, act, c.ownerActor(), user, before, c.snapshot(t, user))
	}
}

// accountProtected proves that the administrator's own account cannot be
// turned off, also after the deployment token itself is revoked.
func accountProtected(t *testing.T, c *accountCase) {
	other := c.user(t, "account-other@example.test")
	refused := func(t *testing.T, marker string) {
		t.Helper()
		before := c.snapshot(t, c.owner)
		if got, err := deactivateAct.run(c.st, c.ctx, c.owner.Email); !errors.Is(err, store.ErrInstanceAdministratorProtected) || !reflect.DeepEqual(got, store.AccountStatusResult{}) {
			t.Fatalf("%s marker: own deactivation answered %+v, %v", marker, got, err)
		}
		c.act(t, reactivateAct, c.ctx, c.owner.Email, accountResult("active", 0))
		requireSameAccount(t, marker+" marker", before, c.snapshot(t, c.owner))
		if admin, err := c.st.AuthorizeInstanceAdministration(c.ctx, c.owner.ID); err != nil || !admin {
			t.Fatalf("%s marker: owner administers=%v err=%v", marker, admin, err)
		}
		for _, act := range []accountActCase{deactivateAct, reactivateAct} {
			c.act(t, act, c.ctx, other.Email, accountResult(act.status, 0))
		}
	}
	refused(t, "live")
	tokens, err := c.st.ListOwnPersonalAccessTokens(c.ctx, c.owner.ID)
	requireOK(t, err)
	revoked := 0
	for _, token := range tokens {
		if token.DeploymentCredential {
			_, err := c.st.RevokeOwnPersonalAccessToken(c.ctx, c.owner.ID, token.ID)
			requireOK(t, err)
			revoked++
		}
	}
	if revoked != 1 {
		t.Fatalf("revoked %d deployment tokens, want 1", revoked)
	}
	refused(t, "revoked")
}

// accountRefused proves the store's own authority check. A caller without the
// authority gets one answer, whether the address has an account or not.
func accountRefused(t *testing.T, c *accountCase) {
	operator := memberWith(t, c.st, c.ctx, "account-operator@example.test", c.x.Workspace, core.WorkspaceRoleOperator)
	target := c.user(t, "account-target@example.test")
	ownerCredential, _ := store.CredentialFromContext(c.ctx)
	withKind := ownerCredential
	withKind.Kind = "agent"
	host := store.HostAccountActor()
	owner := store.Actor{ID: store.UserActorID(c.owner.ID), Role: core.ActorUser}
	bare := t.Context()
	callers := []struct {
		name string
		ctx  context.Context
		acts []accountActCase
	}{
		{"an operator", userContext(bare, operator.ID), []accountActCase{deactivateAct, reactivateAct}},
		{"the owner's name with an operator's credential", store.WithActor(userContext(bare, operator.ID), owner), []accountActCase{deactivateAct, reactivateAct}},
		{"an operator's name with the owner's credential", store.WithActor(store.WithCredential(bare, ownerCredential), store.Actor{ID: store.UserActorID(operator.ID), Role: core.ActorUser}), []accountActCase{deactivateAct, reactivateAct}},
		{"the owner without a credential", store.WithActor(bare, owner), []accountActCase{deactivateAct, reactivateAct}},
		{"a credential of another kind", store.WithActor(store.WithCredential(bare, withKind), owner), []accountActCase{deactivateAct, reactivateAct}},
		{"the system", store.WithActor(bare, store.SystemActor()), []accountActCase{deactivateAct, reactivateAct}},
		{"the host with a credential", store.WithActor(store.WithCredential(bare, ownerCredential), host), []accountActCase{deactivateAct, reactivateAct}},
		{"the host", store.WithActor(bare, host), []accountActCase{deactivateAct}},
	}
	before := c.snapshot(t, target)
	for _, caller := range callers {
		for _, act := range caller.acts {
			for _, email := range []string{target.Email, c.owner.Email, "account-nobody@example.test"} {
				got, err := act.run(c.st, caller.ctx, email)
				if !errors.Is(err, store.ErrInstanceAdministrationRequired) || errors.Is(err, store.ErrNotFound) || !reflect.DeepEqual(got, store.AccountStatusResult{}) {
					t.Fatalf("%s by %s for %s answered %+v, %v", act.name, caller.name, email, got, err)
				}
			}
		}
	}
	for _, act := range []accountActCase{deactivateAct, reactivateAct} {
		if _, err := act.run(c.st, bare, target.Email); !errors.Is(err, store.ErrMissingActor) {
			t.Fatalf("%s without an actor: %v", act.name, err)
		}
	}
	requireSameAccount(t, "refused callers", before, c.snapshot(t, target))
	c.act(t, deactivateAct, c.ctx, target.Email, accountResult("deactivated", 0))
	c.requireStatusOnly(t, deactivateAct, c.ownerActor(), target, before, c.snapshot(t, target))

	// A deactivated owner administers nothing, and no operator takes the
	// owner's place. The host command brings the owner back.
	deactivateUser(t, c.x, c.ctx, c.owner.ID)
	off := c.snapshot(t, c.owner)
	for _, ctx := range []context.Context{c.ctx, userContext(bare, operator.ID)} {
		for _, email := range []string{c.owner.Email, target.Email, "account-nobody@example.test"} {
			if _, err := reactivateAct.run(c.st, ctx, email); !errors.Is(err, store.ErrInstanceAdministrationRequired) {
				t.Fatalf("reactivation of %s without an active administrator: %v", email, err)
			}
		}
	}
	requireSameAccount(t, "no active administrator", off, c.snapshot(t, c.owner))
	c.act(t, reactivateAct, store.WithActor(bare, host), c.owner.Email, accountResult("active", 0))
	c.requireStatusOnly(t, reactivateAct, host, c.owner, off, c.snapshot(t, c.owner))
	c.act(t, reactivateAct, c.ctx, target.Email, accountResult("active", 0))
}

// accountOperators proves which workspaces a deactivation reports. A workspace
// where the administrator has a role is named, and any other is only counted.
func accountOperators(t *testing.T, c *accountCase) {
	target := c.user(t, "account-sole@example.test")
	peer := c.user(t, "account-peer@example.test")
	absent := c.user(t, "account-absent@example.test")
	workspace := map[string]string{}
	for _, name := range []string{"z-sole", "a-sole", "m-active-peer", "k-inactive-peer", "unrelated", "viewer-only", "hidden-b", "hidden-a", "hidden-active-peer"} {
		workspace[name] = newForeignWorkspace(t, c.x, "account-"+name)
		if !strings.HasPrefix(name, "hidden") {
			c.grantIn(t, c.owner.Email, workspace[name], core.WorkspaceRoleViewer)
		}
	}
	for _, name := range []string{"z-sole", "a-sole", "m-active-peer", "k-inactive-peer", "hidden-b", "hidden-a", "hidden-active-peer"} {
		c.grantIn(t, target.Email, workspace[name], core.WorkspaceRoleOperator)
	}
	for _, name := range []string{"m-active-peer", "hidden-active-peer"} {
		c.grantIn(t, peer.Email, workspace[name], core.WorkspaceRoleOperator)
	}
	// A maintainer is no operator, so this member fills no vacancy.
	c.grantIn(t, peer.Email, workspace["a-sole"], core.WorkspaceRoleMaintainer)
	for _, name := range []string{"k-inactive-peer", "unrelated", "viewer-only"} {
		c.grantIn(t, absent.Email, workspace[name], core.WorkspaceRoleOperator)
	}
	c.grantIn(t, target.Email, workspace["viewer-only"], core.WorkspaceRoleViewer)
	c.act(t, deactivateAct, c.ctx, absent.Email, accountResult("deactivated", 0, workspace["unrelated"], workspace["viewer-only"]))

	named := []string{workspace["a-sole"], workspace["k-inactive-peer"], workspace["z-sole"]}
	want := accountResult("deactivated", 2, named...)
	before := c.snapshot(t, target)
	c.act(t, deactivateAct, c.ctx, target.Email, want)
	off := c.snapshot(t, target)
	c.requireStatusOnly(t, deactivateAct, c.ownerActor(), target, before, off)
	c.act(t, deactivateAct, c.ctx, target.Email, want)
	requireSameAccount(t, "repeat", off, c.snapshot(t, target))
	text := oauthJSONText(t, want)
	for _, hidden := range []string{"hidden-a", "hidden-b", "hidden-active-peer"} {
		if strings.Contains(text, workspace[hidden]) {
			t.Fatalf("the answer names the hidden workspace %s", hidden)
		}
	}
	// A repeat reads the workspaces as they are now: the last peer leaves two
	// more without an operator, and an operator that comes back fills one.
	c.act(t, deactivateAct, c.ctx, peer.Email, accountResult("deactivated", 1, workspace["m-active-peer"]))
	c.act(t, deactivateAct, c.ctx, target.Email, accountResult("deactivated", 3, workspace["a-sole"], workspace["k-inactive-peer"], workspace["m-active-peer"], workspace["z-sole"]))
	c.act(t, reactivateAct, c.ctx, absent.Email, accountResult("active", 0))
	c.act(t, deactivateAct, c.ctx, target.Email, accountResult("deactivated", 3, workspace["a-sole"], workspace["m-active-peer"], workspace["z-sole"]))
	c.act(t, reactivateAct, c.ctx, target.Email, accountResult("active", 0))
	result, err := c.st.ReactivateAccount(c.ctx, target.Email)
	requireOK(t, err)
	if got := oauthJSONText(t, result); got != `{"status":"active","workspaces_without_active_operator":[],"other_workspaces_without_active_operator":0}` {
		t.Fatalf("reactivation answers %s", got)
	}
	member := c.user(t, "account-nonoperator@example.test")
	c.grantIn(t, member.Email, workspace["a-sole"], core.WorkspaceRoleMaintainer)
	result, err = c.st.DeactivateAccount(c.ctx, member.Email)
	requireOK(t, err)
	if got := oauthJSONText(t, result); got != `{"status":"deactivated","workspaces_without_active_operator":[],"other_workspaces_without_active_operator":0}` {
		t.Fatalf("deactivation of a person who operates nothing answers %s", got)
	}
}

// accountArchived proves that a deactivation neither names nor counts an
// archived workspace, and that both acts still work for a person who has a
// role in one.
func accountArchived(t *testing.T, c *accountCase) {
	user := c.user(t, "account-archived@example.test")
	workspace := map[string]string{}
	for _, name := range []string{"archived-named", "archived-hidden", "live-named", "live-hidden"} {
		workspace[name] = newForeignWorkspace(t, c.x, "account-"+name)
		c.grantIn(t, user.Email, workspace[name], core.WorkspaceRoleOperator)
		if strings.HasSuffix(name, "named") {
			c.grantIn(t, c.owner.Email, workspace[name], core.WorkspaceRoleViewer)
		}
	}
	archived := []string{workspace["archived-named"], workspace["archived-hidden"]}
	live := []string{workspace["live-named"], workspace["live-hidden"]}
	as := userContext(c.x.Context, user.ID)
	archive := func(ids []string) {
		t.Helper()
		for _, id := range ids {
			state, err := c.st.ArchiveWorkspace(as, id, id)
			requireOK(t, err)
			if !state.Changed || !state.Archived {
				t.Fatalf("archive of %s = %+v", id, state)
			}
		}
	}
	restore := func(ids []string) {
		t.Helper()
		for _, id := range ids {
			state, err := c.st.RestoreWorkspace(as, id)
			requireOK(t, err)
			if !state.Changed || state.Archived {
				t.Fatalf("restore of %s = %+v", id, state)
			}
		}
	}
	// Each step turns the account off, repeats that, and turns it on again. The
	// roles in the archived workspaces stay stored through every act.
	step := func(want store.AccountStatusResult) {
		t.Helper()
		before := c.snapshot(t, user)
		if roles := before.roles(RevocationBindings); len(roles) != 4 {
			t.Fatalf("the account has %d roles, want 4", len(roles))
		}
		c.act(t, deactivateAct, c.ctx, user.Email, want)
		off := c.snapshot(t, user)
		c.requireStatusOnly(t, deactivateAct, c.ownerActor(), user, before, off)
		c.act(t, deactivateAct, c.ctx, user.Email, want)
		requireSameAccount(t, "repeat", off, c.snapshot(t, user))
		c.act(t, reactivateAct, c.ctx, user.Email, accountResult("active", 0))
		c.requireStatusOnly(t, reactivateAct, c.ownerActor(), user, off, c.snapshot(t, user))
	}
	both := []string{workspace["archived-named"], workspace["live-named"]}
	slices.Sort(both)
	step(accountResult("deactivated", 2, both...))
	archive(archived)
	step(accountResult("deactivated", 1, workspace["live-named"]))
	archive(live)
	step(accountResult("deactivated", 0))
	restore(append(archived, live...))
	step(accountResult("deactivated", 2, both...))
}

// lineageLinks returns every projected link of the first workspace as text that
// holds each stored field, its provenance included, in a fixed order.
func (c *accountCase) lineageLinks(t *testing.T) []string {
	t.Helper()
	stored, err := c.st.ListLineageLinks(c.ctx)
	requireOK(t, err)
	var out []string
	for _, link := range stored {
		out = append(out, oauthJSONText(t, link))
	}
	slices.Sort(out)
	return out
}

// dependentTask creates a task that depends on another one, which is a real
// relation for the lineage projector.
func (c *accountCase) dependentTask(t *testing.T) (task, dependency string) {
	t.Helper()
	first := createTask(t, c.st, c.ctx, c.x.Workspace, core.TaskQueued, core.StageImplement)
	second := core.NewTaskID()
	requireOK(t, c.st.CreateTaskWithDependencies(c.ctx, core.Task{ID: second, Workspace: c.x.Workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + second,
		Title: "Dependent", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}, []string{first}))
	return second, first
}

// accountRebuild proves that the two events belong to the deployment alone and
// give the lineage projector nothing to project.
func accountRebuild(t *testing.T, c *accountCase) {
	user := c.user(t, "account-rebuild@example.test")
	c.grantIn(t, user.Email, c.x.Workspace, core.WorkspaceRoleOperator)
	links := func() []string { t.Helper(); return c.lineageLinks(t) }
	empty := links()
	c.dependentTask(t)
	projected := links()
	if len(projected) <= len(empty) {
		t.Fatalf("the projector made %d links from a task dependency", len(projected)-len(empty))
	}
	for _, act := range []accountActCase{deactivateAct, reactivateAct} {
		before := c.snapshot(t, user)
		c.act(t, act, c.ctx, user.Email, accountResult(act.status, 0))
		c.requireStatusOnly(t, act, c.ownerActor(), user, before, c.snapshot(t, user))
		if after := links(); !slices.Equal(after, projected) {
			t.Fatalf("%s changed the links from %d to %d", act.name, len(projected), len(after))
		}
	}
	// The in-memory reader returns deployment events for every workspace, so
	// only the databases can show that no workspace holds a copy.
	if c.production {
		for _, workspace := range []string{c.x.Workspace, c.second} {
			events, err := c.x.WorkspaceEvents(store.WithWorkspace(c.x.Context, workspace), "identity.")
			requireOK(t, err)
			if len(events) != 0 {
				t.Fatalf("workspace %s holds %d deployment events", workspace, len(events))
			}
		}
	}
	result, err := c.st.RebuildLineage(c.ctx, core.LineageRebuildRequest{Reason: "account status conformance", RequestID: core.NewTaskID()})
	requireOK(t, err)
	if result.Projected == 0 {
		t.Fatal("the rebuild projected no link")
	}
	if after := links(); !slices.Equal(after, projected) {
		t.Fatalf("the rebuild changed the links from %d to %d", len(projected), len(after))
	}
	if events := c.x.DeploymentEvents(t, c.ctx, "identity.account_"); len(events) != 2 {
		t.Fatalf("the ledger holds %d account status events after the rebuild, want 2", len(events))
	}
}

// accountRace is one write that meets an account status act which holds its
// locks. contend runs the write and answers its error.
type accountRace struct {
	name  string
	wait  IdentityWait
	setup func(*testing.T, *accountCase, core.IdentityUser)
	// held is the act that the test holds, a deactivation when it is empty.
	held    accountActCase
	contend func(*accountCase, context.Context, core.IdentityUser) error
	// first is the held act's answer, and check reads the outcome.
	first func(*accountCase) store.AccountStatusResult
	check func(*testing.T, *accountCase, core.IdentityUser, error)
}

// accountConcurrent holds one act under its locks and proves by the store's
// own report that the other write waits for it. Both then finish in that order.
func accountConcurrent(t *testing.T, factory Factory) {
	const password = "account race password"
	var (
		link   core.IssuedSignInLink
		second store.AccountStatusResult
	)
	operated := func(t *testing.T, c *accountCase, user core.IdentityUser) {
		c.grantIn(t, c.owner.Email, c.second, core.WorkspaceRoleViewer)
		c.grantIn(t, user.Email, c.second, core.WorkspaceRoleOperator)
	}
	plain := func(*accountCase) store.AccountStatusResult { return accountResult("deactivated", 0) }
	vacant := func(c *accountCase) store.AccountStatusResult { return accountResult("deactivated", 0, c.second) }
	refusedCredential := func(sessions int) func(*testing.T, *accountCase, core.IdentityUser, error) {
		return func(t *testing.T, c *accountCase, user core.IdentityUser, err error) {
			if !errors.Is(err, core.ErrInvalidCredential) {
				t.Fatalf("the sign-in answered %v, want a refusal", err)
			}
			if got := len(c.snapshot(t, user).table(RevocationSessions)); got != sessions {
				t.Fatalf("the account has %d sessions, want %d", got, sessions)
			}
		}
	}
	peerEmail := "account-race-peer@example.test"
	races := []accountRace{
		{name: "the same deactivation", wait: IdentityWaitAct, setup: operated, first: vacant,
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) (err error) {
				second, err = c.st.DeactivateAccount(ctx, user.Email)
				return err
			},
			check: func(t *testing.T, c *accountCase, _ core.IdentityUser, err error) {
				if want := accountResult("deactivated", 0, c.second); err != nil || !reflect.DeepEqual(second, want) {
					t.Fatalf("the second deactivation answered %+v, %v, want %+v", second, err, want)
				}
			}},
		{name: "the same reactivation", wait: IdentityWaitAct, held: reactivateAct,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				c.act(t, deactivateAct, c.ctx, user.Email, accountResult("deactivated", 0))
			},
			first: func(*accountCase) store.AccountStatusResult { return accountResult("active", 0) },
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) (err error) {
				second, err = c.st.ReactivateAccount(ctx, user.Email)
				return err
			},
			check: func(t *testing.T, _ *accountCase, _ core.IdentityUser, err error) {
				if err != nil || !reflect.DeepEqual(second, accountResult("active", 0)) {
					t.Fatalf("the second reactivation answered %+v, %v", second, err)
				}
			}},
		{name: "the other operator", wait: IdentityWaitAct, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				operated(t, c, user)
				c.user(t, peerEmail)
				c.grantIn(t, peerEmail, c.second, core.WorkspaceRoleOperator)
			},
			contend: func(c *accountCase, ctx context.Context, _ core.IdentityUser) (err error) {
				second, err = c.st.DeactivateAccount(ctx, peerEmail)
				return err
			},
			// Only the act that takes the last operator reports the workspace.
			check: func(t *testing.T, c *accountCase, _ core.IdentityUser, err error) {
				if want := accountResult("deactivated", 0, c.second); err != nil || !reflect.DeepEqual(second, want) {
					t.Fatalf("the last operator's deactivation answered %+v, %v, want %+v", second, err, want)
				}
			}},
		{name: "a role grant", wait: IdentityWaitEmail, first: plain,
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) error {
				_, err := c.st.GrantWorkspaceRole(ctx, user.Email, c.second, core.WorkspaceRoleOperator)
				return err
			},
			check: func(t *testing.T, c *accountCase, user core.IdentityUser, err error) {
				requireOK(t, err)
				state := c.snapshot(t, user)
				if len(state.table(RevocationBindings)) != 0 || state.roles(RevocationInvitations)[c.second] != core.WorkspaceRoleOperator {
					t.Fatal("a grant after the deactivation made a role instead of an invitation")
				}
			}},
		{name: "an invitation's end", wait: IdentityWaitEmail, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				deactivateUser(t, c.x, c.ctx, user.ID)
				c.grantIn(t, user.Email, c.second, core.WorkspaceRoleViewer)
				c.x.ReactivateUser(t, c.ctx, user.ID)
			},
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) error {
				return c.st.RevokeWorkspaceInvitation(ctx, user.Email, c.second)
			},
			check: func(t *testing.T, c *accountCase, user core.IdentityUser, err error) {
				requireOK(t, err)
				if left := c.snapshot(t, user).table(RevocationInvitations); len(left) != 0 {
					t.Fatalf("%d invitations are left", len(left))
				}
			}},
		{name: "a role removal", wait: IdentityWaitWorkspace, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				operated(t, c, user)
				c.user(t, peerEmail)
				c.grantIn(t, peerEmail, c.second, core.WorkspaceRoleOperator)
			},
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) error {
				return c.st.RevokeWorkspaceRole(ctx, user.ID, c.second)
			},
			check: func(t *testing.T, c *accountCase, user core.IdentityUser, err error) {
				requireOK(t, err)
				if left := c.snapshot(t, user).table(RevocationBindings); len(left) != 0 {
					t.Fatalf("%d roles are left", len(left))
				}
			}},
		{name: "an invitation's use", wait: IdentityWaitWorkspace, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				operated(t, c, user)
				peer := c.user(t, peerEmail)
				c.grantIn(t, peerEmail, c.second, core.WorkspaceRoleOperator)
				deactivateUser(t, c.x, c.ctx, peer.ID)
				c.grantIn(t, peerEmail, c.second, core.WorkspaceRoleViewer)
				c.x.ReactivateUser(t, c.ctx, peer.ID)
				var err error
				link, err = c.st.IssueSignInLink(systemContext(c.x.Context), peerEmail)
				requireOK(t, err)
			},
			contend: func(c *accountCase, ctx context.Context, _ core.IdentityUser) error {
				_, _, err := c.st.RedeemSignInLink(ctx, link.Value)
				return err
			},
			check: func(t *testing.T, c *accountCase, _ core.IdentityUser, err error) {
				requireOK(t, err)
				for _, row := range c.x.RevocationSnapshot(t, c.ctx, peerEmail) {
					if row.Table == RevocationInvitations || row.Table == RevocationBindings && row.Value != string(core.WorkspaceRoleViewer) {
						t.Fatalf("the use of the invitation left %s with %s", row.Table, row.Value)
					}
				}
			}},
		{name: "an archive", wait: IdentityWaitWorkspace, setup: operated, first: vacant,
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) error {
				_, err := c.st.ArchiveWorkspace(userContext(ctx, user.ID), c.second, c.second)
				return err
			},
			// The person who asks for the archive is off when it runs.
			check: func(t *testing.T, c *accountCase, _ core.IdentityUser, err error) {
				if archived, readErr := c.st.WorkspaceArchived(c.ctx, c.second); !errors.Is(err, store.ErrNotFound) || readErr != nil || archived {
					t.Fatalf("an archive by a deactivated person: err=%v archived=%v read=%v", err, archived, readErr)
				}
			}},
		{name: "a link's use", wait: IdentityWaitEmail, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				var err error
				link, err = c.st.IssueSignInLink(systemContext(c.x.Context), user.Email)
				requireOK(t, err)
			},
			contend: func(c *accountCase, ctx context.Context, _ core.IdentityUser) error {
				_, _, err := c.st.RedeemSignInLink(ctx, link.Value)
				return err
			},
			check: refusedCredential(0)},
		{name: "a member's recovery link", wait: IdentityWaitEmail, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				c.grantIn(t, user.Email, c.second, core.WorkspaceRoleViewer)
			},
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) (err error) {
				link, err = c.st.IssueMemberRecoveryLink(store.WithWorkspace(ctx, c.second), c.second, user.ID)
				return err
			},
			// The account was active when the operator asked, and off when the
			// link would have been stored.
			check: func(t *testing.T, c *accountCase, user core.IdentityUser, err error) {
				state := c.snapshot(t, user)
				if !errors.Is(err, store.ErrNotFound) || link != (core.IssuedSignInLink{}) || len(state.table(RevocationLinks)) != 0 {
					t.Fatalf("a recovery link after the deactivation: err=%v, %d stored links", err, len(state.table(RevocationLinks)))
				}
				if len(state.table(RevocationBindings)) != 1 {
					t.Fatal("the refused member holds no role, so the case proves nothing about the status")
				}
			}},
		{name: "a password sign-in", wait: IdentityWaitAccount, first: plain,
			setup: func(t *testing.T, c *accountCase, user core.IdentityUser) {
				requireOK(t, c.st.SetOwnPassword(c.x.Context, user.ID, c.session(t, user.Email).ID, "", password))
			},
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) error {
				_, _, err := c.st.SignInWithPassword(ctx, user.Email, password)
				return err
			},
			check: refusedCredential(1)},
		{name: "a new access token", wait: IdentityWaitAccount, first: plain,
			contend: func(c *accountCase, ctx context.Context, user core.IdentityUser) error {
				_, err := c.st.IssueOwnPersonalAccessToken(ctx, user.ID, "late")
				return err
			},
			check: func(t *testing.T, c *accountCase, user core.IdentityUser, err error) {
				if err == nil || len(c.snapshot(t, user).tokens) != 0 {
					t.Fatalf("a deactivated account got a token: err=%v", err)
				}
			}},
	}
	for _, race := range races {
		t.Run(race.name, func(t *testing.T) {
			c := newAccountCase(t, factory)
			user := c.user(t, "account-race@example.test")
			if race.setup != nil {
				race.setup(t, c, user)
			}
			held := race.held
			if held.run == nil {
				held = deactivateAct
			}
			ctx, cancel := context.WithTimeout(c.ctx, 60*time.Second)
			defer cancel()
			before := c.x.DeploymentEvents(t, c.ctx, held.kind)

			locked, release := make(chan struct{}), make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			var lockedOnce sync.Once
			holding := store.WithIdentityTestHook(ctx, func(stage string) error {
				if stage == store.IdentityHookAccountStatusLocked {
					lockedOnce.Do(func() { close(locked) })
					<-release
				}
				return nil
			})
			type outcome struct {
				result store.AccountStatusResult
				err    error
			}
			first := make(chan outcome, 1)
			go func() {
				result, err := held.run(c.st, holding, user.Email)
				first <- outcome{result, err}
			}()
			select {
			case <-locked:
			case got := <-first:
				t.Fatalf("the held act finished without its locks: %+v", got)
			}

			waiting := make(chan struct{})
			var waitingOnce sync.Once
			contending := store.WithIdentityTestHook(ctx, func(stage string) error {
				// The in-memory archive tells of its own step right before it
				// asks for the store lock, which the held act has.
				if stage == store.IdentityHookStoreLockWaiting || stage == store.IdentityHookWorkspaceArchiveLocking {
					waitingOnce.Do(func() { close(waiting) })
				}
				return nil
			})
			done := make(chan struct{})
			var contendErr error
			go func() {
				defer close(done)
				contendErr = race.contend(c, contending, user)
			}()
			if c.x.AwaitIdentityWait != nil {
				c.x.AwaitIdentityWait(t, ctx, race.wait, done)
			} else {
				select {
				case <-waiting:
				case <-done:
					t.Fatalf("the write finished without waiting for %s", race.wait)
				case <-ctx.Done():
					t.Fatalf("the write never waited for %s", race.wait)
				}
			}
			releaseOnce()
			got := <-first
			if want := race.first(c); got.err != nil || !reflect.DeepEqual(got.result, want) {
				t.Fatalf("the held act answered %+v, %v, want %+v", got.result, got.err, want)
			}
			<-done
			race.check(t, c, user, contendErr)
			added := requireAppended(t, "status events", before, c.x.DeploymentEvents(t, c.ctx, held.kind))
			want := []string{user.ID}
			if race.name == "the other operator" {
				peer, ok := c.accountID(t, peerEmail)
				if !ok {
					t.Fatal("the other operator has no account")
				}
				want = append(want, peer)
			}
			var targets []string
			for _, event := range added {
				id, _ := eventPayload(t, event)["user_id"].(string)
				targets = append(targets, id)
			}
			if !slices.Equal(targets, want) {
				t.Fatalf("the status events name %v, want %v", targets, want)
			}
		})
	}
}

// accountID reads the ID of the one account that email has.
func (c *accountCase) accountID(t *testing.T, email string) (string, bool) {
	t.Helper()
	for _, row := range c.x.RevocationSnapshot(t, c.ctx, email) {
		if row.Table == RevocationUsers {
			return row.ID, true
		}
	}
	return "", false
}

// memberLinkCase is one fresh deployment for the recovery link cases.
type memberLinkCase struct {
	*accountCase
	links revocationCase
}

// runMemberRecoveryLink covers the link that an operator sends to a member.
// Each case has a deployment of its own.
func runMemberRecoveryLink(t *testing.T, factory Factory) {
	for _, test := range []struct {
		name string
		run  func(*testing.T, *memberLinkCase)
	}{
		{"member", memberLinkIssued},
		{"self", memberLinkSelf},
		{"sender", memberLinkSender},
		{"unknown", memberLinkUnknown},
		{"inactive", memberLinkInactive},
		{"foreign", memberLinkForeign},
		{"removed", memberLinkRemoved},
		{"archived", memberLinkArchived},
		{"replace", memberLinkReplace},
		{"auditFault", memberLinkAuditFault},
		{"outcome", memberLinkOutcome},
		{"pending", memberLinkPending},
		{"publicNamed", memberLinkPublicNamed},
		{"lastOperator", memberLinkLastOperator},
		{"lowered", memberLinkLowered},
		{"replay", memberLinkReplay},
		{"replayControl", memberLinkReplayControl},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newAccountCase(t, factory)
			test.run(t, &memberLinkCase{accountCase: c, links: revocationCase{x: c.x, st: c.st, ctx: c.ctx, owner: c.owner, second: c.second}})
		})
	}
}

// member makes an active account with a role in workspace.
func (c *memberLinkCase) member(t *testing.T, email, workspace string, role core.WorkspaceRole) core.IdentityUser {
	t.Helper()
	return memberWith(t, c.st, c.ctx, email, workspace, role)
}

// in is the request context of sender for an act in workspace.
func (c *memberLinkCase) in(workspace string, sender core.IdentityUser) context.Context {
	return store.WithWorkspace(userContext(c.x.Context, sender.ID), workspace)
}

// send has sender issue a recovery link, and proves everything that the act
// stored: one new link that names the member, the end of each earlier unused
// link, one issue event, and one workspace event that names the workspace, the
// member and the sender and holds nothing of the link.
func (c *memberLinkCase) send(t *testing.T, workspace string, sender, member core.IdentityUser) (core.IssuedSignInLink, RevocationRow) {
	t.Helper()
	before := c.links.state(t, member.Email)
	link, err := c.st.IssueMemberRecoveryLink(c.in(workspace, sender), workspace, member.ID)
	requireOK(t, err)
	row := c.links.issued(t, member.Email, link)
	if row.UserID != member.ID {
		t.Fatalf("the link names account %q, want %s", row.UserID, member.ID)
	}
	after := c.links.state(t, member.Email)
	for _, table := range []string{RevocationUsers, RevocationSessions, RevocationBindings, RevocationInvitations} {
		requireSameRows(t, "recovery link", before.table(table), after.table(table))
	}
	kept := slices.DeleteFunc(after.table(RevocationLinks), func(stored RevocationRow) bool { return stored.ID == row.ID })
	earlier := before.table(RevocationLinks)
	if len(kept) != len(earlier) {
		t.Fatalf("the act left %d earlier links of %d", len(kept), len(earlier))
	}
	for i, old := range earlier {
		if !old.RedeemedAt.IsZero() {
			requireSameRows(t, "a used link", earlier[i:i+1], kept[i:i+1])
			continue
		}
		if kept[i].ID != old.ID || kept[i].UserID != old.UserID || !kept[i].ExpiresAt.Equal(old.ExpiresAt) || kept[i].RedeemedAt.IsZero() {
			t.Fatalf("earlier link %s is unused=%v or changed more than its use time", old.ID, kept[i].RedeemedAt.IsZero())
		}
	}

	actor := store.UserActorID(sender.ID)
	issued := requireAppended(t, "recovery link deployment ledger", before.deployment, after.deployment)
	if len(issued) != 1 || issued[0].Kind != "identity.signin_link_issued" || issued[0].ActorID != actor || issued[0].ActorRole != core.ActorUser {
		t.Fatalf("the act recorded %d deployment events, want one issue by the sender", len(issued))
	}
	if payload := eventPayload(t, issued[0]); !reflect.DeepEqual(payload, map[string]any{"signin_link_id": row.ID, "email": member.Email}) {
		t.Fatalf("the issue event has %d keys or other values than the link ID and the email", len(payload))
	}
	for scope := range before.workspace {
		added := requireAppended(t, "recovery link ledger of "+scope, before.workspace[scope], after.workspace[scope])
		if scope != workspace {
			if len(added) != 0 {
				t.Fatalf("the act recorded %d events in %s", len(added), scope)
			}
			continue
		}
		if len(added) != 1 || added[0].Kind != "workspace.member_recovery_link_sent" {
			t.Fatalf("the act recorded %d events in the workspace, want one recovery link", len(added))
		}
		if added[0].ActorID != actor || added[0].ActorRole != core.ActorUser {
			t.Fatalf("the recovery link's actor is %s with role %s, want the sender %s", added[0].ActorID, added[0].ActorRole, actor)
		}
		if added[0].TaskID != "" || added[0].JobID != "" {
			t.Fatalf("the recovery link names task %q and job %q", added[0].TaskID, added[0].JobID)
		}
		var keys []string
		payload := eventPayload(t, added[0])
		for key := range payload {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"sent_by", "user_id", "workspace_id"}) {
			t.Fatalf("the recovery link's event has the keys %v, want sent_by, user_id and workspace_id", keys)
		}
		if payload["workspace_id"] != workspace || payload["user_id"] != member.ID || payload["sent_by"] != sender.ID {
			t.Fatal("the recovery link's event names another workspace, member or sender")
		}
	}
	for _, event := range append(slices.Clone(issued), c.workspaceLedger(t, workspace)...) {
		if strings.Contains(string(event.Payload), link.Value) || strings.Contains(string(event.Payload), "cv_signin_") {
			t.Fatalf("event %d of kind %s holds a link", event.ID, event.Kind)
		}
	}
	return link, row
}

func (c *memberLinkCase) workspaceLedger(t *testing.T, workspace string) []core.Event {
	t.Helper()
	return workspaceEventsOf(t, c.x, workspace, "workspace.member_recovery_link_sent")
}

// refuse proves that userID gets no link in workspace: the answer is not
// found with an empty result, and no row or ledger changes. watched is the
// address whose rows are compared.
func (c *memberLinkCase) refuse(t *testing.T, workspace, userID, watched string) {
	t.Helper()
	before := c.links.state(t, watched)
	link, err := c.st.IssueMemberRecoveryLink(c.in(workspace, c.owner), workspace, userID)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a recovery link for a refused user answered %v, want not found", err)
	}
	if link != (core.IssuedSignInLink{}) {
		t.Fatalf("a refusal answered an email=%v and a link=%v", link.Email != "", link.Value != "")
	}
	requireSameState(t, "a refused recovery link", before, c.links.state(t, watched))
}

// hostLink issues a link on the host, so a refusal has an unused link that it
// could end.
func (c *memberLinkCase) hostLink(t *testing.T, email string) (core.IssuedSignInLink, RevocationRow) {
	t.Helper()
	link, err := c.st.IssueSignInLink(systemContext(c.x.Context), email)
	requireOK(t, err)
	return link, c.links.issued(t, email, link)
}

// memberLinkIssued sends a link as an operator who does not own the
// deployment, and the member signs in with it and keeps the same role.
func memberLinkIssued(t *testing.T, c *memberLinkCase) {
	operator := c.member(t, "link-operator@example.test", c.second, core.WorkspaceRoleOperator)
	member := c.member(t, "link-member@example.test", c.second, core.WorkspaceRoleExecutor)
	c.grantIn(t, member.Email, c.x.Workspace, core.WorkspaceRoleViewer)
	link, row := c.send(t, c.second, operator, member)
	c.links.redeemed(t, member.Email, link, row, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleExecutor, c.x.Workspace: core.WorkspaceRoleViewer})
}

// memberLinkSelf lets an operator send a link to themselves.
func memberLinkSelf(t *testing.T, c *memberLinkCase) {
	operator := c.member(t, "link-self@example.test", c.second, core.WorkspaceRoleOperator)
	link, row := c.send(t, c.second, operator, operator)
	c.links.redeemed(t, operator.Email, link, row, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleOperator})
}

// memberLinkSender refuses a caller whose credential, actor or workspace does
// not name the person that the event would name.
func memberLinkSender(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-sender@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	person := c.in(c.x.Workspace, c.owner)
	before := c.links.state(t, member.Email)
	for _, caller := range []struct {
		name string
		ctx  context.Context
	}{
		{"no credential", store.WithWorkspace(systemContext(c.x.Context), c.x.Workspace)},
		{"another actor", store.WithActor(person, store.Actor{ID: store.UserActorID(member.ID), Role: core.ActorUser})},
		{"no person", store.WithCredential(person, core.AuthenticatedCredential{ID: "conformance", Kind: core.CredentialUser})},
		{"another workspace", store.WithWorkspace(person, c.second)},
	} {
		link, err := c.st.IssueMemberRecoveryLink(caller.ctx, c.x.Workspace, member.ID)
		if err == nil || errors.Is(err, store.ErrNotFound) || link != (core.IssuedSignInLink{}) {
			t.Fatalf("%s: error=%v, email=%v, link=%v, want a failure with an empty result", caller.name, err, link.Email != "", link.Value != "")
		}
	}
	requireSameState(t, "a caller without a matching person", before, c.links.state(t, member.Email))
	c.send(t, c.x.Workspace, c.owner, member)
}

// memberLinkUnknown refuses an ID that names nobody, also one that differs
// from a member's only by case or by space, and one that no database can hold.
func memberLinkUnknown(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-unknown@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	c.hostLink(t, member.Email)
	for _, id := range []string{"usr_missing", "", member.ID + " ", " " + member.ID, strings.ToUpper(member.ID), member.Email, member.ID + "\x00", "usr_\xff"} {
		c.refuse(t, c.x.Workspace, id, member.Email)
	}
	c.refuse(t, c.x.Workspace+"-missing", member.ID, member.Email)
	c.send(t, c.x.Workspace, c.owner, member)
}

// memberLinkInactive refuses a deactivated account that still holds its role,
// and serves the same account once it is active again.
func memberLinkInactive(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-inactive@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	c.hostLink(t, member.Email)
	c.act(t, deactivateAct, c.ctx, member.Email, accountResult("deactivated", 0))
	if held := c.links.state(t, member.Email).roles(RevocationBindings); held[c.x.Workspace] != core.WorkspaceRoleViewer {
		t.Fatalf("the deactivated account holds %v, want its role", held)
	}
	c.refuse(t, c.x.Workspace, member.ID, member.Email)
	c.act(t, reactivateAct, c.ctx, member.Email, accountResult("active", 0))
	c.send(t, c.x.Workspace, c.owner, member)
}

// memberLinkForeign refuses a person whose only role is in another workspace,
// although the sender operates both, and leaves that person's own link.
func memberLinkForeign(t *testing.T, c *memberLinkCase) {
	c.grantIn(t, c.owner.Email, c.second, core.WorkspaceRoleOperator)
	member := c.member(t, "link-foreign@example.test", c.second, core.WorkspaceRoleViewer)
	link, row := c.hostLink(t, member.Email)
	c.refuse(t, c.x.Workspace, member.ID, member.Email)
	c.links.redeemed(t, member.Email, link, row, map[string]core.WorkspaceRole{c.second: core.WorkspaceRoleViewer})
	c.send(t, c.second, c.owner, member)
}

// memberLinkRemoved refuses an active account that lost its role.
func memberLinkRemoved(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-removed@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	c.send(t, c.x.Workspace, c.owner, member)
	requireOK(t, c.st.RevokeWorkspaceRole(c.ctx, member.ID, c.x.Workspace))
	c.refuse(t, c.x.Workspace, member.ID, member.Email)
	c.grantIn(t, member.Email, c.x.Workspace, core.WorkspaceRoleViewer)
	c.send(t, c.x.Workspace, c.owner, member)
}

// memberLinkArchived refuses a member of an archived workspace, and serves the
// same member after the restore.
func memberLinkArchived(t *testing.T, c *memberLinkCase) {
	c.grantIn(t, c.owner.Email, c.second, core.WorkspaceRoleOperator)
	member := c.member(t, "link-archived@example.test", c.second, core.WorkspaceRoleViewer)
	c.hostLink(t, member.Email)
	workspace, err := c.st.GetWorkspace(c.ctx, c.second)
	requireOK(t, err)
	_, err = c.st.ArchiveWorkspace(c.ctx, c.second, workspace.Name)
	requireOK(t, err)
	c.refuse(t, c.second, member.ID, member.Email)
	_, err = c.st.RestoreWorkspace(c.ctx, c.second)
	requireOK(t, err)
	c.send(t, c.second, c.owner, member)
}

// memberLinkReplace proves that only the newest link works.
func memberLinkReplace(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-replace@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	issue := func() core.IssuedSignInLink {
		t.Helper()
		link, err := c.st.IssueMemberRecoveryLink(c.in(c.x.Workspace, c.owner), c.x.Workspace, member.ID)
		requireOK(t, err)
		return link
	}
	first, second := issue(), issue()
	if first.Value == second.Value {
		t.Fatal("the second link repeats the first")
	}
	before := c.links.state(t, member.Email)
	if _, _, err := c.st.RedeemSignInLink(c.x.Context, first.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("the first link still redeems after the second was issued: error=%v", err)
	}
	requireSameState(t, "a replaced link", before, c.links.state(t, member.Email))
	c.links.redeemed(t, member.Email, second, c.links.issued(t, member.Email, second), map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleViewer})
}

// memberLinkAuditFault proves that the link is stored before its event is
// recorded, and that a failure at either step leaves no link and no event and
// keeps the earlier link.
func memberLinkAuditFault(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-audit@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	earlier, row := c.hostLink(t, member.Email)
	before := c.links.state(t, member.Email)
	broken := errors.New("the step cannot finish")
	attempt := func(failAt string) ([]string, core.IssuedSignInLink, error) {
		var stages []string
		ctx := store.WithIdentityTestHook(c.in(c.x.Workspace, c.owner), func(stage string) error {
			if stage != store.IdentityHookSignInLinkStored && stage != store.IdentityHookRecoveryLinkAudit {
				return nil
			}
			stages = append(stages, stage)
			if stage == failAt {
				return broken
			}
			return nil
		})
		link, err := c.st.IssueMemberRecoveryLink(ctx, c.x.Workspace, member.ID)
		return stages, link, err
	}
	both := []string{store.IdentityHookSignInLinkStored, store.IdentityHookRecoveryLinkAudit}
	for _, fault := range []struct {
		stage string
		want  []string
	}{{store.IdentityHookRecoveryLinkAudit, both}, {store.IdentityHookSignInLinkStored, both[:1]}} {
		stages, link, err := attempt(fault.stage)
		if !slices.Equal(stages, fault.want) {
			t.Fatalf("the act ran the steps %v, want %v", stages, fault.want)
		}
		if !errors.Is(err, broken) || link != (core.IssuedSignInLink{Email: member.Email}) {
			t.Fatalf("a failure at %s answered error=%v, link=%v, want the failure with only the member's email", fault.stage, err, link.Value != "")
		}
		requireSameState(t, "a failure at "+fault.stage, before, c.links.state(t, member.Email))
	}
	c.links.redeemed(t, member.Email, earlier, row, map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleViewer})
	if stages, link, err := attempt(""); err != nil || link.Value == "" || !slices.Equal(stages, both) {
		t.Fatalf("the act without a failure ran %v and answered error=%v, link=%v", stages, err, link.Value != "")
	}
}

// memberLinkOutcome proves that a delivery outcome is recorded for a member
// who has no invitation, once for each delivery.
func memberLinkOutcome(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-outcome@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	c.send(t, c.x.Workspace, c.owner, member)
	if pending := c.links.state(t, member.Email).table(RevocationInvitations); len(pending) != 0 {
		t.Fatalf("the member has %d invitations, want none", len(pending))
	}
	for _, outcome := range []string{"fallback", "sent", "failed"} {
		before := c.links.state(t, member.Email)
		requireOK(t, c.st.RecordInvitationDelivery(c.in(c.x.Workspace, c.owner), member.Email, outcome))
		after := c.links.state(t, member.Email)
		added := requireAppended(t, outcome+" outcome", before.deployment, after.deployment)
		if len(added) != 1 || added[0].Kind != "identity.invitation_delivery_"+outcome || added[0].ActorID != store.UserActorID(c.owner.ID) || added[0].ActorRole != core.ActorUser {
			t.Fatalf("the %s outcome recorded %d deployment events, want one by the sender", outcome, len(added))
		}
		if payload := eventPayload(t, added[0]); !reflect.DeepEqual(payload, map[string]any{"email": member.Email}) {
			t.Fatalf("the %s outcome has %d keys or another value than the member's email", outcome, len(payload))
		}
		before.deployment = after.deployment
		requireSameState(t, outcome+" outcome", before, after)
	}
	before := c.links.state(t, member.Email)
	if err := c.st.RecordInvitationDelivery(c.in(c.x.Workspace, c.owner), member.Email, "lost"); err == nil {
		t.Fatal("an unknown outcome was recorded")
	}
	requireSameState(t, "an unknown outcome", before, c.links.state(t, member.Email))
}

// invited gives an account with a role a pending invitation in each workspace,
// through the public acts: a deactivated account is invited, not bound.
func (c *memberLinkCase) invited(t *testing.T, member core.IdentityUser, workspaces ...string) {
	t.Helper()
	c.act(t, deactivateAct, c.ctx, member.Email, accountResult("deactivated", 0))
	for _, workspace := range workspaces {
		c.links.grant(t, member.Email, workspace, core.WorkspaceRoleMaintainer)
	}
	c.act(t, reactivateAct, c.ctx, member.Email, accountResult("active", 0))
}

// signsIn redeems a link that names member. It proves that the redemption opened
// one session and turned every pending invitation into a role with its event,
// and that a second use is refused and changes nothing.
func (c *memberLinkCase) signsIn(t *testing.T, member core.IdentityUser, link core.IssuedSignInLink, row RevocationRow, roles map[string]core.WorkspaceRole) {
	t.Helper()
	c.links.redeemed(t, member.Email, link, row, roles)
	c.links.usedUp(t, member.Email, link)
}

// memberLinkPending proves that sending a recovery link leaves the member's
// pending invitations pending, that the end of an invitation still ends an
// unused recovery link, and that using a link turns only the invitations that
// are left, one or several, into roles.
func memberLinkPending(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-pending@example.test", c.x.Workspace, core.WorkspaceRoleViewer)
	c.invited(t, member, c.x.Workspace, c.second)
	held := c.links.state(t, member.Email)
	if roles := held.roles(RevocationInvitations); len(roles) != 2 || held.roles(RevocationBindings)[c.x.Workspace] != core.WorkspaceRoleViewer {
		t.Fatalf("the member has the invitations %v and the roles %v, want two and the first role", roles, held.roles(RevocationBindings))
	}
	revoked := func(workspace string) {
		link, row := c.send(t, c.x.Workspace, c.owner, member)
		requireRevoked := c.links.revoke(t, member.Email, workspace)
		c.links.refused(t, member.Email, link, row)
		requireRevoked(t)
	}
	want := map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleMaintainer}
	revoked(c.second)
	link, row := c.send(t, c.x.Workspace, c.owner, member)
	c.signsIn(t, member, link, row, want)

	c.invited(t, member, c.second)
	revoked(c.second)
	link, row = c.send(t, c.x.Workspace, c.owner, member)
	c.signsIn(t, member, link, row, want)

	c.invited(t, member, c.x.Workspace, c.second)
	link, row = c.send(t, c.x.Workspace, c.owner, member)
	want[c.second] = core.WorkspaceRoleMaintainer
	c.signsIn(t, member, link, row, want)
}

// memberLinkPublicNamed repeats the revocation of a link that names an
// account with the public account acts, beside a twin that nobody revokes.
func memberLinkPublicNamed(t *testing.T, c *memberLinkCase) {
	resent := func(email string) (core.IdentityUser, core.IssuedSignInLink, RevocationRow) {
		user := c.user(t, email)
		c.invited(t, user, c.x.Workspace)
		link, err := c.st.IssueInvitationSignInLink(c.ctx, c.x.Workspace, email, store.SignInLinkResend)
		requireOK(t, err)
		row := c.links.issued(t, email, link)
		if row.UserID != user.ID {
			t.Fatalf("the resent link names account %q, want %s", row.UserID, user.ID)
		}
		return user, link, row
	}
	user, link, row := resent("link-named@example.test")
	twin, kept, keptRow := resent("link-named-twin@example.test")
	requireRevoked := c.links.revoke(t, user.Email, c.x.Workspace)
	after := c.links.refused(t, user.Email, link, row)
	requireRevoked(t)
	if users := after.table(RevocationUsers); len(users) != 1 || users[0].ID != user.ID || users[0].Value != "active" || len(after.table(RevocationSessions)) != 0 {
		t.Fatalf("the refused link left %d accounts and %d sessions, want the same active account without a session", len(users), len(after.table(RevocationSessions)))
	}
	c.signsIn(t, twin, kept, keptRow, map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleMaintainer})
}

// assigned creates a task of workspace that user holds.
func (c *memberLinkCase) assigned(t *testing.T, workspace string, user core.IdentityUser) string {
	t.Helper()
	ctx := c.in(workspace, c.owner)
	task := createTask(t, c.st, ctx, workspace, core.TaskQueued, core.StageImplement)
	if _, err := taskops.New(c.st).SetAssignee(ctx, task, user.ID); err != nil {
		t.Fatal(err)
	}
	c.holds(t, workspace, task, user.ID)
	return task
}

// holds proves that userID is the task's assignee, or that nobody is when it is
// empty.
func (c *memberLinkCase) holds(t *testing.T, workspace, task, userID string) {
	t.Helper()
	stored, err := c.st.GetTask(c.in(workspace, c.owner), task)
	requireOK(t, err)
	if held := stored.Assignee != nil && stored.Assignee.UserID == userID; held != (userID != "") || userID == "" && stored.Assignee != nil {
		t.Fatalf("task %s in %s has the assignee %+v, want %q", task, workspace, stored.Assignee, userID)
	}
}

func (c *memberLinkCase) taskEvents(t *testing.T, workspace, task string) []core.Event {
	t.Helper()
	events, err := c.st.ListEvents(c.in(workspace, c.owner), task)
	requireOK(t, err)
	return events
}

// requireCleared proves that the redemption cleared the task's assignee with
// one event by the account.
func (c *memberLinkCase) requireCleared(t *testing.T, workspace, task string, before []core.Event, member core.IdentityUser) {
	t.Helper()
	c.holds(t, workspace, task, "")
	added := requireAppended(t, "assignment ledger", before, c.taskEvents(t, workspace, task))
	if len(added) != 1 || added[0].Kind != "task.assignee.cleared" || added[0].ActorID != store.UserActorID(member.ID) || added[0].ActorRole != core.ActorUser {
		t.Fatalf("the redemption recorded %+v for the task, want one cleared assignment by the account", added)
	}
	if payload := eventPayload(t, added[0]); !reflect.DeepEqual(payload, map[string]any{"assignee_user_id": "", "revoked_user_id": member.ID}) {
		t.Fatalf("the cleared assignment's payload is %v", payload)
	}
}

// memberLinkLastOperator proves that no way to use an invitation lowers the
// last operator of a workspace. A refusal keeps the person's safe invitation
// too, and the same link works once another operator exists. One link names the
// account and the other was sent while the account was off.
func memberLinkLastOperator(t *testing.T, c *memberLinkCase) {
	for _, named := range []bool{true, false} {
		suffix := fmt.Sprintf("-named-%v@example.test", named)
		scope := newForeignWorkspace(t, c.x, fmt.Sprintf("last-%v", named))
		links := c.links
		links.second = scope
		member := c.member(t, "link-last"+suffix, scope, core.WorkspaceRoleOperator)
		other := c.member(t, "link-other"+suffix, scope, core.WorkspaceRoleOperator)
		task := c.assigned(t, scope, member)

		c.act(t, deactivateAct, c.ctx, member.Email, accountResult("deactivated", 0))
		links.grant(t, member.Email, c.x.Workspace, core.WorkspaceRoleMaintainer)
		links.grant(t, member.Email, scope, core.WorkspaceRoleViewer)
		send := func() core.IssuedSignInLink {
			link, err := c.st.IssueInvitationSignInLink(c.ctx, scope, member.Email, store.SignInLinkInvitation)
			requireOK(t, err)
			return link
		}
		var link core.IssuedSignInLink
		if !named {
			link = send()
		}
		c.act(t, reactivateAct, c.ctx, member.Email, accountResult("active", 0))
		if named {
			link = send()
		}
		row := links.issued(t, member.Email, link)
		if (row.UserID != "") != named {
			t.Fatalf("the link names account %q, want a named link=%v", row.UserID, named)
		}
		requireOK(t, c.st.RevokeWorkspaceRole(c.ctx, other.ID, scope))

		before, events := links.state(t, member.Email), c.taskEvents(t, scope, task)
		unchanged := func(what string) {
			t.Helper()
			requireSameState(t, what, before, links.state(t, member.Email))
			c.holds(t, scope, task, member.ID)
			if added := requireAppended(t, what, events, c.taskEvents(t, scope, task)); len(added) != 0 {
				t.Fatalf("%s recorded %d events for the task", what, len(added))
			}
		}
		session, user, err := c.st.RedeemSignInLink(c.x.Context, link.Value)
		if !errors.Is(err, store.ErrLastWorkspaceOperator) || session != (core.DashboardSession{}) || user != (core.IdentityUser{}) {
			t.Fatalf("a link that lowers the last operator (named=%v) opened session %q for %q: error=%v, want the last operator refusal", named, session.ID, user.ID, err)
		}
		unchanged("the refused link")
		if _, err := c.st.ProvisionIdentityUser(c.ctx, member.Email, "Again"); !errors.Is(err, store.ErrLastWorkspaceOperator) {
			t.Fatalf("provisioning that lowers the last operator: error=%v, want the last operator refusal", err)
		}
		unchanged("the refused provisioning")

		c.grantIn(t, other.Email, scope, core.WorkspaceRoleOperator)
		links.redeemed(t, member.Email, link, row, map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleMaintainer, scope: core.WorkspaceRoleViewer})
		links.usedUp(t, member.Email, link)
		c.requireCleared(t, scope, task, events, member)
	}
}

// memberLinkLowered proves that an invitation that takes away the right to
// claim work clears the person's assignments in that workspace only. A lower
// role that keeps the right keeps the assignments, and so does another member.
func memberLinkLowered(t *testing.T, c *memberLinkCase) {
	member := c.member(t, "link-lowered@example.test", c.x.Workspace, core.WorkspaceRoleContributor)
	c.grantIn(t, member.Email, c.second, core.WorkspaceRoleContributor)
	peer := c.member(t, "link-lowered-peer@example.test", c.x.Workspace, core.WorkspaceRoleContributor)
	lost := []string{c.assigned(t, c.x.Workspace, member), c.assigned(t, c.x.Workspace, member)}
	kept, others := c.assigned(t, c.second, member), c.assigned(t, c.x.Workspace, peer)

	c.act(t, deactivateAct, c.ctx, member.Email, accountResult("deactivated", 0))
	c.links.grant(t, member.Email, c.x.Workspace, core.WorkspaceRoleViewer)
	c.links.grant(t, member.Email, c.second, core.WorkspaceRoleExecutor)
	c.act(t, reactivateAct, c.ctx, member.Email, accountResult("active", 0))
	link, row := c.hostLink(t, member.Email)
	before := map[string][]core.Event{}
	for _, task := range append(slices.Clone(lost), others) {
		before[task] = c.taskEvents(t, c.x.Workspace, task)
	}
	before[kept] = c.taskEvents(t, c.second, kept)

	c.signsIn(t, member, link, row, map[string]core.WorkspaceRole{c.x.Workspace: core.WorkspaceRoleViewer, c.second: core.WorkspaceRoleExecutor})
	for _, task := range lost {
		c.requireCleared(t, c.x.Workspace, task, before[task], member)
	}
	c.holds(t, c.second, kept, member.ID)
	c.holds(t, c.x.Workspace, others, peer.ID)
	if added := requireAppended(t, "kept assignment", before[kept], c.taskEvents(t, c.second, kept)); len(added) != 0 {
		t.Fatalf("the redemption recorded %d events for a kept assignment", len(added))
	}
	if added := requireAppended(t, "another member's assignment", before[others], c.taskEvents(t, c.x.Workspace, others)); len(added) != 0 {
		t.Fatalf("the redemption recorded %d events for another member's task", len(added))
	}
}

// memberLinkReplay proves that the event gives the lineage projector nothing
// to project, now or in a rebuild.
func memberLinkReplay(t *testing.T, c *memberLinkCase) {
	c.dependentTask(t)
	projected := c.lineageLinks(t)
	if len(projected) == 0 {
		t.Fatal("the projector made no link from a task dependency")
	}
	c.send(t, c.x.Workspace, c.owner, c.member(t, "link-replay@example.test", c.x.Workspace, core.WorkspaceRoleViewer))
	if after := c.lineageLinks(t); !slices.Equal(after, projected) {
		t.Fatalf("the recovery link changed the projected links from %d to %d", len(projected), len(after))
	}
	events := c.workspaceLedger(t, c.x.Workspace)
	if len(events) != 1 {
		t.Fatalf("the workspace holds %d recovery link events, want 1", len(events))
	}
	if projection := store.ProjectLineageEvent(c.x.Workspace, events[0]); !reflect.DeepEqual(projection, store.LineageEventProjection{}) {
		t.Fatalf("the event projects %d links and suppresses %d, want none", len(projection.Links), len(projection.Suppresses))
	}
	result, err := c.st.RebuildLineage(c.ctx, core.LineageRebuildRequest{Reason: "recovery link conformance", RequestID: core.NewTaskID()})
	requireOK(t, err)
	if result.Projected == 0 {
		t.Fatal("the rebuild projected no link")
	}
	if after := c.lineageLinks(t); !slices.Equal(after, projected) {
		t.Fatalf("the rebuild changed the projected links from %d to %d", len(projected), len(after))
	}
}

// memberLinkReplayControl proves that a rebuild does replay events: it brings
// back a link that a recorded dependency event names and that is missing.
func memberLinkReplayControl(t *testing.T, c *memberLinkCase) {
	if c.x.SeedEvents == nil {
		t.Fatal("conformance fixture must provide SeedEvents for the recovery link cases")
	}
	first := createTask(t, c.st, c.ctx, c.x.Workspace, core.TaskQueued, core.StageImplement)
	second := createTask(t, c.st, c.ctx, c.x.Workspace, core.TaskQueued, core.StageImplement)
	before := c.lineageLinks(t)
	c.x.SeedEvents(t, c.ctx, 0, []core.Event{{ID: 1, TaskID: second, Kind: "task.dependency_added", At: time.Now().UTC().Truncate(time.Microsecond),
		Payload: core.JSONPayload(map[string]any{"task_id": second, "depends_on_task_id": first})}})
	if missing := c.lineageLinks(t); !slices.Equal(missing, before) {
		t.Fatalf("the seeded event projected %d links by itself", len(missing)-len(before))
	}
	_, err := c.st.RebuildLineage(c.ctx, core.LineageRebuildRequest{Reason: "recovery link control", RequestID: core.NewTaskID()})
	requireOK(t, err)
	restored := 0
	stored, err := c.st.ListLineageLinks(c.ctx)
	requireOK(t, err)
	for _, link := range stored {
		if link.Kind == "depends_on" && link.SrcID == second && link.DstID == first {
			restored++
		}
	}
	if restored != 1 {
		t.Fatalf("the rebuild restored %d dependency links, want 1", restored)
	}
}
