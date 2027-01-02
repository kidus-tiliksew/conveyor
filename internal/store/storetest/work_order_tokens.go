package storetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// workOrderTokenCase is one fresh workspace with an active issuer, a second
// member, and a foreign workspace.
type workOrderTokenCase struct {
	*accountCase
	member   core.IdentityUser
	sessions int
}

func newWorkOrderTokenCase(t *testing.T, factory Factory) *workOrderTokenCase {
	t.Helper()
	c := &workOrderTokenCase{accountCase: newAccountCase(t, factory)}
	c.member = c.user(t, "work-order-token-member@example.test")
	c.grantIn(t, c.member.Email, c.x.Workspace, core.WorkspaceRoleExecutor)
	return c
}

func (c *workOrderTokenCase) queued(t *testing.T) core.WorkOrder {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	return seedQueuedTaskOrder(t, c.x, newAggregateTask(t, c.x), now, now)
}

func (c *workOrderTokenCase) issue(t *testing.T, orderID, issuer string, ttl time.Duration) store.IssuedWorkOrderToken {
	t.Helper()
	issued, err := c.st.IssueWorkOrderToken(c.ctx, store.WorkOrderTokenIssue{WorkOrderID: orderID, IssuerUserID: issuer, TTL: ttl})
	requireOK(t, err)
	return issued
}

func (c *workOrderTokenCase) claim(userID, tokenID string) core.WorkOrderClaim {
	c.sessions++
	session := fmt.Sprintf("work-order-token-session-%d", c.sessions)
	return core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(userID), SessionID: session, ClientToken: session + "-client", Lease: time.Minute,
		ExecutionTimeout: time.Hour, OwnerUserID: userID, WorkOrderTokenID: tokenID}
}

func (c *workOrderTokenCase) resolve(t *testing.T, secret string) store.WorkOrderToken {
	t.Helper()
	token, err := c.st.ResolveWorkOrderToken(c.x.Context, secret)
	requireOK(t, err)
	return token
}

func (c *workOrderTokenCase) requireRefused(t *testing.T, what, secret string) {
	t.Helper()
	if _, err := c.st.ResolveWorkOrderToken(c.x.Context, secret); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("%s: resolve answered %v, want the invalid credential refusal", what, err)
	}
}

func (c *workOrderTokenCase) order(t *testing.T, id string) core.WorkOrder {
	t.Helper()
	order, err := c.st.GetWorkOrder(c.x.Context, id)
	requireOK(t, err)
	return order
}

// runWorkOrderTokens covers issue, lookup, claim binding, scope, permission
// loss, expiry, revocation, release, and reclaim of work-order tokens on
// every backend with the same cases.
// case: REQ-6
func runWorkOrderTokens(t *testing.T, factory Factory) {
	for _, test := range []struct {
		name string
		run  func(*testing.T, *workOrderTokenCase)
	}{
		{"IssueAndLookup", workOrderTokenIssueAndLookup},
		{"Lifetime", workOrderTokenLifetime},
		{"WrongScope", workOrderTokenWrongScope},
		{"ClaimBinding", workOrderTokenClaimBinding},
		{"PersonalClaim", workOrderTokenPersonalClaim},
		{"BindingLost", workOrderTokenBindingLost},
		{"ClaimedOrder", workOrderTokenClaimedOrder},
		{"ReleaseAndReclaim", workOrderTokenReleaseAndReclaim},
		{"Revoke", workOrderTokenRevoke},
		{"Deactivation", workOrderTokenDeactivation},
		{"PermissionLoss", workOrderTokenPermissionLoss},
		{"Finish", workOrderTokenFinish},
		{"Close", workOrderTokenClose},
		{"RevokedBeforeWrite", workOrderTokenRevokedBeforeWrite},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, newWorkOrderTokenCase(t, factory)) })
	}
}

// workOrderTokenIssueAndLookup proves that an issue returns the secret once,
// that the store keeps only what the lookup returns, and that redaction
// removes the secret.
// case: AC-6.3
func workOrderTokenIssueAndLookup(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	before := time.Now().UTC()
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	if !store.WellFormedWorkOrderToken(issued.Secret) || !strings.HasPrefix(issued.Secret, core.WorkOrderTokenPrefix) {
		t.Fatal("the issued secret does not have the work-order token shape")
	}
	if strings.Contains(issued.Token.ID, issued.Secret[len(core.WorkOrderTokenPrefix):len(core.WorkOrderTokenPrefix)+8]) {
		t.Fatal("the public ID repeats part of the secret")
	}
	token := issued.Token
	if token.WorkspaceID != c.x.Workspace || token.WorkOrderID != order.ID || token.IssuerUserID != c.owner.ID || token.AttemptID != "" || token.Revoked() {
		t.Fatalf("issued token = %+v", token)
	}
	if token.IssuedAt.Before(before.Add(-time.Second)) || token.ExpiresAt.Sub(token.IssuedAt) != store.DefaultWorkOrderTokenTTL {
		t.Fatalf("issued at %s expires at %s, want the default lifetime", token.IssuedAt, token.ExpiresAt)
	}
	if got := c.resolve(t, issued.Secret); got != token {
		t.Fatalf("lookup = %+v, want %+v", got, token)
	}
	if !store.WorkOrderTokenAdmitsOrder(token, c.order(t, order.ID), time.Now()) {
		t.Fatal("an unbound token does not admit its queued order")
	}
	clean, stats := redact.New(nil).Redact("worker token " + issued.Secret + " leaked")
	if strings.Contains(clean, issued.Secret) || stats.Total() == 0 {
		t.Fatal("redaction kept the token secret")
	}
	c.requireRefused(t, "an unknown token", core.WorkOrderTokenPrefix+strings.Repeat("A", 43))
	c.requireRefused(t, "a malformed token", issued.Secret+"x")
	c.requireRefused(t, "a personal access token", "conformance-bootstrap")
	second := c.issue(t, order.ID, c.owner.ID, 0)
	if second.Secret == issued.Secret || second.Token.ID == token.ID {
		t.Fatal("two issues returned the same token")
	}
}

// workOrderTokenLifetime proves the lifetime bounds and that the expiry
// instant itself already fails.
func workOrderTokenLifetime(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	short := c.issue(t, order.ID, c.owner.ID, time.Second)
	if got := short.Token.ExpiresAt.Sub(short.Token.IssuedAt); got != time.Second {
		t.Fatalf("a one-second token lives %s", got)
	}
	if store.WorkOrderTokenUsable(short.Token, short.Token.ExpiresAt) || !store.WorkOrderTokenUsable(short.Token, short.Token.ExpiresAt.Add(-time.Microsecond)) {
		t.Fatal("the expiry instant is not the first refused instant")
	}
	longest := c.issue(t, order.ID, c.owner.ID, store.MaxWorkOrderTokenTTL)
	if got := longest.Token.ExpiresAt.Sub(longest.Token.IssuedAt); got != store.MaxWorkOrderTokenTTL {
		t.Fatalf("the longest token lives %s", got)
	}
	for _, ttl := range []time.Duration{store.MaxWorkOrderTokenTTL + time.Second, time.Millisecond, -time.Second} {
		if _, err := c.st.IssueWorkOrderToken(c.ctx, store.WorkOrderTokenIssue{WorkOrderID: order.ID, IssuerUserID: c.owner.ID, TTL: ttl}); err == nil {
			t.Fatalf("an issue with lifetime %s succeeded", ttl)
		}
	}
	deadline := time.Until(short.Token.ExpiresAt) + 50*time.Millisecond
	time.Sleep(deadline)
	c.requireRefused(t, "an expired token", short.Secret)
	c.resolve(t, longest.Secret)
}

// workOrderTokenWrongScope proves that an order of another workspace is
// missing for an issue and a revocation, and that an unknown order is too.
// case: AC-6.1
func workOrderTokenWrongScope(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	foreign := store.WithWorkspace(c.ctx, c.second)
	if _, err := c.st.IssueWorkOrderToken(foreign, store.WorkOrderTokenIssue{WorkOrderID: order.ID, IssuerUserID: c.owner.ID}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an issue in another workspace answered %v", err)
	}
	if _, err := c.st.IssueWorkOrderToken(c.ctx, store.WorkOrderTokenIssue{WorkOrderID: "missing-order", IssuerUserID: c.owner.ID}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an issue for a missing order answered %v", err)
	}
	if err := c.st.RevokeWorkOrderToken(foreign, order.ID, issued.Token.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a revocation in another workspace answered %v", err)
	}
	other := c.queued(t)
	if err := c.st.RevokeWorkOrderToken(c.ctx, other.ID, issued.Token.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a revocation under another order answered %v", err)
	}
	if token := c.resolve(t, issued.Secret); token.Revoked() {
		t.Fatal("a refused revocation revoked the token")
	}
	if store.WorkOrderTokenAdmitsOrder(issued.Token, c.order(t, other.ID), time.Now()) {
		t.Fatal("a token admits another order")
	}
}

// workOrderTokenClaimBinding proves that a claim binds its own token to the
// new attempt and revokes every other queued token of the order.
func workOrderTokenClaimBinding(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	own := c.issue(t, order.ID, c.owner.ID, 0)
	competing := c.issue(t, order.ID, c.member.ID, 0)
	neighbour := c.queued(t)
	kept := c.issue(t, neighbour.ID, c.owner.ID, 0)
	claimed, err := ClaimWorkOrder(c.ctx, c.st, order.ID, c.claim(c.owner.ID, own.Token.ID))
	requireOK(t, err)
	bound := c.resolve(t, own.Secret)
	if bound.AttemptID == "" || bound.AttemptID != claimed.AttemptID {
		t.Fatalf("the claim bound attempt %q, want %q", bound.AttemptID, claimed.AttemptID)
	}
	if !store.WorkOrderTokenAdmitsOrder(bound, c.order(t, order.ID), time.Now()) {
		t.Fatal("the bound token does not admit its live claim")
	}
	if store.WorkOrderTokenAdmitsOrder(own.Token, c.order(t, order.ID), time.Now()) {
		t.Fatal("the unbound form of the token still admits the claimed order")
	}
	c.requireRefused(t, "a competing queued token", competing.Secret)
	if token := c.resolve(t, kept.Secret); token.Revoked() || token.AttemptID != "" {
		t.Fatal("a claim changed another order's token")
	}
}

// workOrderTokenPersonalClaim proves that a claim without a token revokes
// the order's queued tokens too.
func workOrderTokenPersonalClaim(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	queued := c.issue(t, order.ID, c.owner.ID, 0)
	_, err := ClaimWorkOrder(c.ctx, c.st, order.ID, c.claim(c.owner.ID, ""))
	requireOK(t, err)
	c.requireRefused(t, "a queued token after a personal claim", queued.Secret)
}

// workOrderTokenBindingLost proves that a claim whose token was revoked
// changes nothing.
func workOrderTokenBindingLost(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	requireOK(t, c.st.RevokeWorkOrderToken(c.ctx, order.ID, issued.Token.ID))
	if _, err := ClaimWorkOrder(c.ctx, c.st, order.ID, c.claim(c.owner.ID, issued.Token.ID)); !errors.Is(err, store.ErrWorkOrderTokenBindingLost) {
		t.Fatalf("a claim with a revoked token answered %v", err)
	}
	if got := c.order(t, order.ID); got.State != core.WorkOrderQueued || got.AttemptID != "" {
		t.Fatalf("a refused claim left the order %s with attempt %q", got.State, got.AttemptID)
	}
	if _, err := ClaimWorkOrder(c.ctx, c.st, order.ID, c.claim(c.owner.ID, "wot_unknown")); !errors.Is(err, store.ErrWorkOrderTokenBindingLost) {
		t.Fatalf("a claim with an unknown token answered %v", err)
	}
}

// workOrderTokenClaimedOrder proves that the claimant can issue a token bound
// to the live attempt and that nobody else can.
func workOrderTokenClaimedOrder(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	claimed, err := ClaimWorkOrder(c.ctx, c.st, order.ID, c.claim(c.owner.ID, ""))
	requireOK(t, err)
	issued := c.issue(t, order.ID, c.owner.ID, store.MaxWorkOrderTokenTTL)
	if issued.Token.AttemptID != claimed.AttemptID {
		t.Fatalf("a token of a claimed order binds %q, want %q", issued.Token.AttemptID, claimed.AttemptID)
	}
	if !claimed.ExecutionDeadline.IsZero() && issued.Token.ExpiresAt.After(claimed.ExecutionDeadline) {
		t.Fatalf("the token outlives the execution deadline: %s after %s", issued.Token.ExpiresAt, claimed.ExecutionDeadline)
	}
	if _, err := c.st.IssueWorkOrderToken(c.ctx, store.WorkOrderTokenIssue{WorkOrderID: order.ID, IssuerUserID: c.member.ID}); !errors.Is(err, store.ErrWorkOrderTokenIneligible) {
		t.Fatalf("an issue for another person's claim answered %v", err)
	}
}

// workOrderTokenReleaseAndReclaim proves that a release ends the bound token
// at once and that a later claim of the same order never revives it.
// case: AC-6.2
func workOrderTokenReleaseAndReclaim(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	claim := c.claim(c.owner.ID, issued.Token.ID)
	_, err := ClaimWorkOrder(c.ctx, c.st, order.ID, claim)
	requireOK(t, err)
	bound := c.resolve(t, issued.Secret)
	_, err = ReleaseWorkerClaim(c.ctx, c.st, order.ID, "", core.WorkOrderRelease{SessionID: claim.SessionID, Reason: "work-order token conformance", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	released := c.order(t, order.ID)
	if store.WorkOrderTokenAdmitsOrder(bound, released, time.Now()) {
		t.Fatalf("a released order in state %s still admits its token", released.State)
	}
	// A released order is claimed again after recovery. The new attempt
	// needs a new token, and the old one stays ended.
	recovered, err := RecoverWorkOrder(c.ctx, c.st, order.ID, "work-order-token-recovery", time.Hour)
	requireOK(t, err)
	if store.WorkOrderTokenAdmitsOrder(bound, c.order(t, recovered.ID), time.Now()) {
		t.Fatal("a recovered order admits the released attempt's token")
	}
	fresh := c.issue(t, recovered.ID, c.owner.ID, 0)
	_, err = ClaimWorkOrder(c.ctx, c.st, recovered.ID, c.claim(c.owner.ID, fresh.Token.ID))
	requireOK(t, err)
	reclaimed := c.order(t, recovered.ID)
	if store.WorkOrderTokenAdmitsOrder(c.resolve(t, issued.Secret), reclaimed, time.Now()) {
		t.Fatal("a reclaim revived the released attempt's token")
	}
	if !store.WorkOrderTokenAdmitsOrder(c.resolve(t, fresh.Secret), reclaimed, time.Now()) {
		t.Fatal("the reclaim's own token does not admit it")
	}
}

// workOrderTokenRevoke proves that a revocation ends the token at once, that a
// repeated one succeeds and changes nothing, and that a reopened store keeps
// it.
func workOrderTokenRevoke(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	live := c.issue(t, order.ID, c.owner.ID, 0)
	requireOK(t, c.st.RevokeWorkOrderToken(c.ctx, order.ID, issued.Token.ID))
	c.requireRefused(t, "a revoked token", issued.Secret)
	requireOK(t, c.st.RevokeWorkOrderToken(c.ctx, order.ID, issued.Token.ID))
	c.requireRefused(t, "a token revoked twice", issued.Secret)
	if got := c.resolve(t, live.Secret); got != live.Token {
		t.Fatalf("a revocation changed another token: %+v", got)
	}
	if c.x.ReopenVerification != nil {
		// The live token tells kept revocations from lost rows.
		reopened := c.x.ReopenVerification(t)
		if _, err := reopened.ResolveWorkOrderToken(c.x.Context, issued.Secret); !errors.Is(err, core.ErrInvalidCredential) {
			t.Fatalf("a reopened store answered %v for a revoked token", err)
		}
		got, err := reopened.ResolveWorkOrderToken(c.x.Context, live.Secret)
		requireOK(t, err)
		if got != live.Token {
			t.Fatalf("a reopened store read the live token as %+v, want %+v", got, live.Token)
		}
	}
}

// workOrderTokenDeactivation proves that an issuer's deactivation revokes the
// tokens it issued and that a reactivation restores none.
// case: AC-6.2
func workOrderTokenDeactivation(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.member.ID, 0)
	kept := c.issue(t, order.ID, c.owner.ID, 0)
	c.act(t, deactivateAct, c.ctx, c.member.Email, accountResult("deactivated", 0))
	c.requireRefused(t, "a deactivated issuer's token", issued.Secret)
	if _, err := c.st.IssueWorkOrderToken(c.ctx, store.WorkOrderTokenIssue{WorkOrderID: order.ID, IssuerUserID: c.member.ID}); !errors.Is(err, store.ErrWorkOrderTokenIneligible) {
		t.Fatalf("an issue by a deactivated account answered %v", err)
	}
	c.act(t, reactivateAct, c.ctx, c.member.Email, accountResult("active", 0))
	c.requireRefused(t, "a token after the issuer's reactivation", issued.Secret)
	c.resolve(t, kept.Secret)
}

// workOrderTokenPermissionLoss proves that a token stops while its issuer may
// not claim work in the workspace, and works again once the issuer may.
// case: AC-6.2
func workOrderTokenPermissionLoss(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.member.ID, 0)
	c.grantIn(t, c.member.Email, c.x.Workspace, core.WorkspaceRoleViewer)
	c.requireRefused(t, "a token of an issuer without claim_work", issued.Secret)
	if _, err := c.st.IssueWorkOrderToken(c.ctx, store.WorkOrderTokenIssue{WorkOrderID: order.ID, IssuerUserID: c.member.ID}); err != nil && !errors.Is(err, store.ErrWorkOrderTokenIneligible) {
		t.Fatalf("an issue by a viewer answered %v", err)
	}
	c.grantIn(t, c.member.Email, c.x.Workspace, core.WorkspaceRoleExecutor)
	c.resolve(t, issued.Secret)
	requireOK(t, c.st.RevokeWorkspaceRole(c.ctx, c.member.ID, c.x.Workspace))
	c.requireRefused(t, "a token of an issuer without a role", issued.Secret)
}

// workOrderTokenFinish proves that a submitted order ends its bound token.
// case: AC-6.2
func workOrderTokenFinish(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	claimed, err := ClaimWorkOrder(c.ctx, c.st, order.ID, c.claim(c.owner.ID, issued.Token.ID))
	requireOK(t, err)
	bound := c.resolve(t, issued.Secret)
	claimed.State, claimed.HeadSHA = core.WorkOrderSubmitted, "token-finish-head"
	_, err = taskops.ExecuteWorkOrder(c.ctx, c.st, claimed.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return c.st.SubmitImplementationCommand(c.ctx, lease, store.ImplementationSubmission{Order: claimed, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
	})
	requireOK(t, err)
	if finished := c.order(t, order.ID); store.WorkOrderTokenAdmitsOrder(bound, finished, time.Now()) {
		t.Fatalf("a %s order admits its token", finished.State)
	}
}

// workOrderTokenClose proves that closing the task ends its order's queued
// and bound tokens.
// case: AC-6.2
func workOrderTokenClose(t *testing.T, c *workOrderTokenCase) {
	queued := c.queued(t)
	waiting := c.issue(t, queued.ID, c.owner.ID, 0)
	_, err := taskops.New(c.st).Perform(c.ctx, queued.TaskID, taskops.Command{Kind: core.TaskCancel})
	requireOK(t, err)
	if closed := c.order(t, queued.ID); store.WorkOrderTokenAdmitsOrder(c.resolveOrZero(t, waiting.Secret), closed, time.Now()) {
		t.Fatalf("a %s order admits its queued token", closed.State)
	}
	claimedOrder := c.queued(t)
	issued := c.issue(t, claimedOrder.ID, c.owner.ID, 0)
	_, err = ClaimWorkOrder(c.ctx, c.st, claimedOrder.ID, c.claim(c.owner.ID, issued.Token.ID))
	requireOK(t, err)
	bound := c.resolve(t, issued.Secret)
	_, err = taskops.New(c.st).Perform(c.ctx, claimedOrder.TaskID, taskops.Command{Kind: core.TaskCancel})
	requireOK(t, err)
	if closed := c.order(t, claimedOrder.ID); store.WorkOrderTokenAdmitsOrder(bound, closed, time.Now()) {
		t.Fatalf("a %s order admits its bound token", closed.State)
	}
}

// resolveOrZero resolves a token, or returns the zero token when the store
// refuses it, for cases where either answer ends the token.
func (c *workOrderTokenCase) resolveOrZero(t *testing.T, secret string) store.WorkOrderToken {
	t.Helper()
	token, err := c.st.ResolveWorkOrderToken(c.x.Context, secret)
	if err != nil && !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatal(err)
	}
	return token
}

// workOrderTokenRevokedBeforeWrite proves that a store write made under a
// token checks the token inside its own write: a revocation that commits
// after the request's first check and before the write stops a renewal, a
// submission, and a release, and none of them changes the order.
// case: AC-6.2
func workOrderTokenRevokedBeforeWrite(t *testing.T, c *workOrderTokenCase) {
	order := c.queued(t)
	issued := c.issue(t, order.ID, c.owner.ID, 0)
	claim := c.claim(c.owner.ID, issued.Token.ID)
	bound := store.WithWorkOrderTokenBinding(c.ctx, store.WorkOrderTokenBinding{TokenID: issued.Token.ID, WorkspaceID: c.x.Workspace, WorkOrderID: order.ID})
	claimed, err := ClaimWorkOrder(bound, c.st, order.ID, claim)
	requireOK(t, err)
	renewed, err := RenewWorkerClaim(bound, c.st, order.ID, "", claim.SessionID, 2*time.Minute)
	requireOK(t, err)
	requireOK(t, c.st.RevokeWorkOrderToken(c.ctx, order.ID, issued.Token.ID))
	before := c.order(t, order.ID)
	for _, write := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"renewal", func(ctx context.Context) error {
			_, err := RenewWorkerClaim(ctx, c.st, order.ID, "", claim.SessionID, 10*time.Minute)
			return err
		}},
		{"submission", func(ctx context.Context) error {
			submitted := renewed
			submitted.State, submitted.HeadSHA = core.WorkOrderSubmitted, "token-revoked-head"
			_, err := taskops.ExecuteWorkOrder(ctx, c.st, claimed.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
				return c.st.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: submitted, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
			})
			return err
		}},
		{"progress report", func(ctx context.Context) error {
			progress := "The worker reports after revocation."
			reportCtx := store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: order.ID, SessionID: claim.SessionID, ClaimantID: claim.ClaimantID})
			_, err := taskops.ExecuteWorkOrder(reportCtx, c.st, claimed.TaskID, taskops.WorkOrderMetadataCommand, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				return c.st.ReportWorkOrderCommand(reportCtx, lease, store.WorkOrderReport{WorkOrderID: order.ID, Progress: &progress,
					Event: core.Event{Kind: "work_order.progress_reported", Payload: core.JSONPayload(map[string]any{"progress": progress})}})
			})
			return err
		}},
		{"release", func(ctx context.Context) error {
			_, err := ReleaseWorkerClaim(ctx, c.st, order.ID, "", core.WorkOrderRelease{SessionID: claim.SessionID, Reason: "work-order token conformance", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
			return err
		}},
	} {
		if err := write.run(bound); !errors.Is(err, store.ErrWorkOrderTokenEnded) {
			t.Fatalf("a %s after revocation answered %v, want the ended-token refusal", write.name, err)
		}
		after := c.order(t, order.ID)
		if after.State != before.State || after.AttemptID != before.AttemptID || !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) || after.HeadSHA != before.HeadSHA || after.Progress != before.Progress {
			t.Fatalf("a refused %s changed the order: state %s lease %s head %q", write.name, after.State, after.LeaseExpiresAt, after.HeadSHA)
		}
	}
	// The same writes without the token still work for the person.
	_, err = RenewWorkerClaim(c.ctx, c.st, order.ID, "", claim.SessionID, 10*time.Minute)
	requireOK(t, err)
}
